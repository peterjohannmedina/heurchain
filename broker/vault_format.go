package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ---------------------------------------------------------------------------
// The vault archive format, shared by /vault/export and /admin/vault/import.
//
// One Markdown file per record:
//
//	---
//	id: <scalar>
//	tenant: <scalar>
//	agent_id: <scalar>
//	created_at: <timestamp>          (empty when the original time is unknown)
//	created_at_state: unknown        (only when the original time is unknown)
//	updated_at: <timestamp>          (version 2)
//	namespace: <scalar>              (version 2)
//	revision: <integer>              (version 2)
//	record_kind: <scalar>            (version 2, only when set)
//	tags: [<scalar>, ...]            (when set, including [])
//	embedding_model: <scalar>        (version 2, only with embedding)
//	embedding: [<float>, ...]        (version 2, only when the record has no text)
//	---
//
//	<text, byte for byte>
//
//	## Metadata
//
//	```json
//	<metadata, indented>
//	```
//
// plus, in version 2, one manifest.json listing every record in the archive.
//
// An all-digit created_at is read by its length: YYYYMMDD (8), Unix seconds (10)
// or Unix milliseconds (13). Import refuses any other integer.
//
// Version 2 only adds to version 1. A version-1 reader skips frontmatter keys
// it does not know and ignores non-Markdown entries, so a known-time archive
// written here still imports into an older broker; a version-1 archive imports
// here. A record using created_at_state: unknown must be restored by a reader
// that understands the field: an older reader sees an empty created_at and may
// substitute import time, which is the loss this field exists to prevent.
// ---------------------------------------------------------------------------

const (
	vaultExportFormat        = "heurchain-vault-export"
	vaultExportFormatVersion = 2
	vaultManifestName        = "manifest.json"

	// vaultMetaTrailer is the exact text the exporter writes between a record's
	// body and its metadata block, and vaultMetaClose what it writes after the
	// block. The importer anchors on the LAST trailer in the file: the exporter
	// always writes it last, and nothing after it can contain it, because the
	// metadata is emitted by json.MarshalIndent, which escapes every newline
	// inside a string and never produces a blank line.
	vaultMetaTrailer = "\n\n## Metadata\n\n```json\n"
	vaultMetaClose   = "\n```\n"
)

// vaultMarkdownDoc is one record as it is written to the archive.
type vaultMarkdownDoc struct {
	ID             string
	Tenant         string
	AgentID        string
	CreatedAt      string
	CreatedAtState string // "unknown" preserves an unknown original time
	UpdatedAt      string
	Namespace      string
	Revision       string
	RecordKind     string
	Tags           []string
	Text           string
	MetaJSON       []byte

	// Embedding is the stored vector as a JSON array. It is written only for a
	// record with no text: every other record is re-embedded from its body on
	// import, but a record that was stored as a bare vector has nothing to
	// re-embed, and without the vector it cannot be restored at all.
	Embedding      string
	EmbeddingModel string
}

func (d vaultMarkdownDoc) render() string {
	var b strings.Builder
	b.Grow(len(d.Text) + len(d.MetaJSON) + len(d.Embedding) + 512)
	b.WriteString("---\n")
	b.WriteString("id: " + yamlScalar(d.ID) + "\n")
	b.WriteString("tenant: " + yamlScalar(d.Tenant) + "\n")
	b.WriteString("agent_id: " + yamlScalar(d.AgentID) + "\n")
	b.WriteString("created_at: " + yamlTimestamp(d.CreatedAt) + "\n")
	if d.CreatedAtState != "" {
		b.WriteString("created_at_state: " + yamlScalar(d.CreatedAtState) + "\n")
	}
	if d.UpdatedAt != "" {
		b.WriteString("updated_at: " + yamlTimestamp(d.UpdatedAt) + "\n")
	}
	if d.Namespace != "" {
		b.WriteString("namespace: " + yamlScalar(d.Namespace) + "\n")
	}
	if d.Revision != "" {
		if _, err := strconv.ParseInt(d.Revision, 10, 64); err == nil {
			b.WriteString("revision: " + d.Revision + "\n")
		} else {
			b.WriteString("revision: " + yamlQuote(d.Revision) + "\n")
		}
	}
	if d.RecordKind != "" {
		b.WriteString("record_kind: " + yamlScalar(d.RecordKind) + "\n")
	}
	// Replay compares stored JSON, so [] must remain distinct from null.
	if d.Tags != nil {
		b.WriteString("tags: [")
		for i, t := range d.Tags {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(yamlScalar(t))
		}
		b.WriteString("]\n")
	}
	if d.Embedding != "" {
		if d.EmbeddingModel != "" {
			b.WriteString("embedding_model: " + yamlScalar(d.EmbeddingModel) + "\n")
		}
		b.WriteString("embedding: " + d.Embedding + "\n")
	}
	b.WriteString("---\n\n")
	b.WriteString(d.Text)
	b.WriteString(vaultMetaTrailer)
	b.Write(d.MetaJSON)
	b.WriteString(vaultMetaClose)
	return b.String()
}

// buildMarkdown renders the fields every format version carries. Kept as the
// narrow entry point for callers that have only those.
func buildMarkdown(id, tenantID, agentID, createdAt string, tags []string, text string, metaJSON []byte) string {
	return vaultMarkdownDoc{
		ID: id, Tenant: tenantID, AgentID: agentID, CreatedAt: createdAt,
		Tags: tags, Text: text, MetaJSON: metaJSON,
	}.render()
}

// ---------------------------------------------------------------------------
// Frontmatter scalars
// ---------------------------------------------------------------------------

// yamlPlainSafe is the only alphabet written without quotes: no YAML
// indicator, no whitespace, nothing a reader could treat as syntax.
var yamlPlainSafe = regexp.MustCompile(`^[A-Za-z0-9_.\-]+$`)

// yamlNumberShaped matches anything built only from the characters a number is
// made of. YAML dialects disagree about which of these are numbers (007,
// 1_000, 1e5, 1.), so all of them are quoted rather than adjudicated.
var yamlNumberShaped = regexp.MustCompile(`^[0-9eE_.+\-]+$`)

// yamlReserved are the plain scalars YAML 1.1 and 1.2 readers resolve to a
// boolean or null. Compared case-insensitively.
var yamlReserved = map[string]struct{}{
	"true": {}, "false": {}, "yes": {}, "no": {}, "on": {}, "off": {},
	"y": {}, "n": {}, "null": {}, "nan": {}, "inf": {},
}

// yamlScalar renders s so that a YAML reader gets the string s back.
//
// The export used to write every value bare, so an ID of 007 was read as the
// integer 7 and a tag of true as a boolean. Quoting everything would fix that,
// but it would also stop an older broker from importing the archive: its
// importer reads frontmatter line by line and would take the quotes as part of
// the ID. So a value is left bare when it cannot be mistaken for anything but
// a string, and quoted otherwise. Quoting is always correct; leaving a value
// bare is the exception that has to be earned.
func yamlScalar(s string) string {
	if yamlPlainOK(s) {
		return s
	}
	return yamlQuote(s)
}

func yamlPlainOK(s string) bool {
	if !yamlPlainSafe.MatchString(s) || yamlNumberShaped.MatchString(s) {
		return false
	}
	if _, reserved := yamlReserved[strings.ToLower(s)]; reserved {
		return false
	}
	if c := s[0]; (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
		return true // a letter-led word that is not a keyword is a string
	}
	// Anything else that starts with a digit, dot, dash or underscore (0x1F,
	// 2026-01-02, .inf, ---) is asked of a real resolver.
	var v interface{}
	if err := yaml.Unmarshal([]byte(s), &v); err != nil {
		return false
	}
	got, ok := v.(string)
	return ok && got == s
}

// yamlQuote writes s as a JSON string, which is also a YAML double-quoted
// scalar: every escape JSON produces is one YAML defines.
func yamlQuote(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return `""`
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

// yamlTimestamp leaves a well-formed timestamp bare, so readers keep seeing a
// timestamp, and quotes anything else. Legacy records hold Unix seconds.
func yamlTimestamp(s string) string {
	if s == "" {
		return ""
	}
	if _, err := time.Parse(time.RFC3339, s); err == nil {
		return s
	}
	if _, err := strconv.ParseInt(s, 10, 64); err == nil {
		return s
	}
	return yamlQuote(s)
}

// parseFrontmatterScalar reverses yamlScalar: a double-quoted value is
// unescaped, anything else is taken as written. An unterminated or malformed
// quoted value is returned as it stands, so the caller's validation rejects it
// rather than this function guessing.
func parseFrontmatterScalar(val string) string {
	val = strings.TrimSpace(val)
	if len(val) >= 2 && val[0] == '"' {
		var s string
		if err := json.Unmarshal([]byte(val), &s); err == nil {
			return s
		}
	}
	return val
}

// parseFrontmatterTags decodes the YAML flow-style array written by the
// exporter, e.g. `[a, b, "123"]`. Preserve an explicitly empty list.
func parseFrontmatterTags(val string) []string {
	val = strings.TrimSpace(val)
	if val == "[]" {
		return []string{}
	}
	val = strings.TrimPrefix(val, "[")
	val = strings.TrimSuffix(val, "]")
	if strings.TrimSpace(val) == "" {
		return nil
	}
	var out []string
	for _, item := range splitFlowItems(val) {
		if item = parseFrontmatterScalar(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// splitFlowItems splits a flow sequence body on the commas that are not inside
// a double-quoted item.
func splitFlowItems(s string) []string {
	var items []string
	start, quoted, escaped := 0, false, false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case escaped:
			escaped = false
		case quoted && c == '\\':
			escaped = true
		case c == '"':
			quoted = !quoted
		case c == ',' && !quoted:
			items = append(items, s[start:i])
			start = i + 1
		}
	}
	return append(items, s[start:])
}

// ---------------------------------------------------------------------------
// Body and metadata block
// ---------------------------------------------------------------------------

// splitVaultBody separates a record's text from its metadata block. body is
// everything after the frontmatter's closing delimiter.
//
// exact is true when the file has the shape the exporter writes. The text is
// then returned byte for byte: it sits between the blank line that follows the
// frontmatter and the last generated trailer. Anchoring on the first
// "## Metadata" heading instead is what cut a memory short when its own text
// contained that heading, and let a JSON block the author wrote replace the
// record's real metadata (an export audit found this).
//
// A file that does not end in the generated trailer was written or edited by
// hand. For those the old tolerant reading is kept, but still from the last
// heading, and only when a JSON block actually follows it.
func splitVaultBody(body string) (text, metaJSON string, exact bool) {
	if strings.HasPrefix(body, "\n") && strings.HasSuffix(body, vaultMetaClose) {
		if at := strings.LastIndex(body, vaultMetaTrailer); at >= 1 {
			metaStart := at + len(vaultMetaTrailer)
			if metaEnd := len(body) - len(vaultMetaClose); metaStart <= metaEnd {
				return body[1:at], body[metaStart:metaEnd], true
			}
		}
	}
	if at := strings.LastIndex(body, "\n## Metadata\n"); at >= 0 {
		section := body[at:]
		if open := strings.Index(section, "```json\n"); open >= 0 {
			after := section[open+len("```json\n"):]
			if fence := strings.LastIndex(after, "\n```"); fence >= 0 {
				return strings.TrimSpace(body[:at]), after[:fence], false
			}
		}
	}
	return strings.TrimSpace(body), "", false
}

// decodeMetadataObject parses a metadata object without passing its numbers
// through float64, which cannot hold an integer above 2^53 exactly. Numbers
// stay as the digits they were written with and are re-encoded unchanged.
func decodeMetadataObject(raw string) (map[string]interface{}, bool) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var m map[string]interface{}
	if err := dec.Decode(&m); err != nil {
		return nil, false
	}
	return m, true
}

// ---------------------------------------------------------------------------
// Entry names
// ---------------------------------------------------------------------------

// vaultEntryNames hands out one archive entry name per record ID.
//
// A record's file is <id>.md. IDs are case-sensitive, most filesystems an
// archive is unpacked onto are not, so CaseTwin.md and casetwin.md are two
// entries in the ZIP and one file on disk, the second silently replacing the
// first. The first ID to claim a name keeps <id>.md; any later ID that differs
// from it only by case gets <id>~<8 hex digits>.md. "~" cannot occur in an ID,
// so a disambiguated name can never be another record's plain name.
//
// Which of two such IDs is seen first follows Redis scan order, so it is not
// fixed between exports; manifest.json records the name each ID was given.
//
// Like seenIDs this keeps a fixed 16 bytes per record rather than the names
// themselves, for the same memory budget.
type vaultEntryNames struct{ claimed seenIDs }

func (n *vaultEntryNames) nameFor(id string) string {
	if n.claimed == nil {
		n.claimed = seenIDs{}
	}
	if n.claimed.add(strings.ToLower(id)) {
		return id + ".md"
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return fmt.Sprintf("%s~%08x.md", id, h.Sum32())
}

// ---------------------------------------------------------------------------
// Manifest
// ---------------------------------------------------------------------------

// vaultManifestEntry is one record's row in manifest.json.
type vaultManifestEntry struct {
	ID             string `json:"id"`
	File           string `json:"file"`
	Status         string `json:"status"` // active | archived, where the record was read from
	Revision       int64  `json:"revision"`
	UpdatedAt      string `json:"updated_at,omitempty"`
	CreatedAtState string `json:"created_at_state,omitempty"`
	TextBytes      int    `json:"text_bytes"`
	TextSHA256     string `json:"text_sha256"` // of the record's text
	FileSHA256     string `json:"file_sha256"` // of the Markdown entry as written
}

// vaultManifestHeader is everything in manifest.json except the record rows.
type vaultManifestHeader struct {
	Format           string `json:"format"`
	FormatVersion    int    `json:"format_version"`
	Tenant           string `json:"tenant"`
	BrokerVersion    string `json:"broker_version"`
	StartedAt        string `json:"started_at"`
	GeneratedAt      string `json:"generated_at"`
	Snapshot         bool   `json:"snapshot"`
	Consistency      string `json:"consistency"`
	Count            int    `json:"count"`
	Active           int    `json:"active"`
	Archived         int    `json:"archived"`
	UnknownCreatedAt int    `json:"unknown_created_at"`
}

// vaultExportConsistency states, inside the artifact, what the listing does and
// does not promise, so a reader does not have to infer it.
const vaultExportConsistency = "Not a point-in-time snapshot. Archived records are listed, then active records, " +
	"then archived records again, so a record that moves between the two tiers once while the export runs is still " +
	"included. Each record is read atomically, as it stood when it was read. A record written after its tier was " +
	"listed, or one that moves in both directions during the export, can be absent; records forgotten before " +
	"they were read are absent by design."

// vaultManifest accumulates the manifest rows on disk and writes them into the
// archive as its last entry.
//
// The rows are spooled to a temporary file, not held in memory: the export
// streams precisely so that a tenant at the 2M-vector ceiling does not have to
// fit in the broker's memory limit, and a few hundred bytes per record would
// quietly undo that.
type vaultManifest struct {
	spool            *os.File
	w                *bufio.Writer
	started          time.Time
	active, archived int
	unknownCreatedAt int
}

func newVaultManifest() (*vaultManifest, error) {
	spool, err := createVaultScratch("vault-export-manifest-*.jsonl")
	if err != nil {
		return nil, fmt.Errorf("create manifest spool: %w", err)
	}
	return &vaultManifest{spool: spool, w: bufio.NewWriter(spool), started: time.Now().UTC()}, nil
}

// discard releases the spool. Safe to call after writeTo.
func (m *vaultManifest) discard() {
	discardVaultScratch(m.spool)
}

func (m *vaultManifest) add(e vaultManifestEntry) error {
	row, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("encode manifest row: %w", err)
	}
	if _, err := m.w.Write(append(row, '\n')); err != nil {
		return fmt.Errorf("spool manifest row: %w", err)
	}
	if e.Status == "archived" {
		m.archived++
	} else {
		m.active++
	}
	if e.CreatedAtState == "unknown" {
		m.unknownCreatedAt++
	}
	return nil
}

// writeTo adds manifest.json to the archive: one JSON object, with one record
// per line inside "records" so the file can also be read line by line.
func (m *vaultManifest) writeTo(zw *zip.Writer, tenantID string) error {
	if err := m.w.Flush(); err != nil {
		return fmt.Errorf("flush manifest spool: %w", err)
	}
	if _, err := m.spool.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind manifest spool: %w", err)
	}
	header, err := json.Marshal(vaultManifestHeader{
		Format:           vaultExportFormat,
		FormatVersion:    vaultExportFormatVersion,
		Tenant:           tenantID,
		BrokerVersion:    brokerVersion,
		StartedAt:        m.started.Format(time.RFC3339),
		GeneratedAt:      time.Now().UTC().Format(time.RFC3339),
		Snapshot:         false,
		Consistency:      vaultExportConsistency,
		Count:            m.active + m.archived,
		Active:           m.active,
		Archived:         m.archived,
		UnknownCreatedAt: m.unknownCreatedAt,
	})
	if err != nil {
		return fmt.Errorf("encode manifest header: %w", err)
	}
	fw, err := zw.Create(vaultManifestName)
	if err != nil {
		return err
	}
	out := bufio.NewWriter(fw)
	// The header is a JSON object; reopen it to append the rows.
	_, _ = out.Write(header[:len(header)-1])
	_, _ = out.WriteString(",\n\"records\":[")
	rows := bufio.NewReader(m.spool)
	for first := true; ; first = false {
		row, err := rows.ReadBytes('\n')
		if len(row) > 0 {
			if !first {
				_ = out.WriteByte(',')
			}
			_ = out.WriteByte('\n')
			_, _ = out.Write(bytes.TrimSuffix(row, []byte{'\n'}))
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read manifest spool: %w", err)
		}
	}
	_, _ = out.WriteString("\n]}\n")
	return out.Flush()
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
