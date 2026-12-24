package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// checkRequiredMembers walks a JSON Schema node and reports every "required"
// member that is not an array of strings naming declared properties. MCP
// clients validate tools/list strictly: a "required": null is rejected by
// schema validators, and a single bad tool can make a client drop the whole
// server's tool list.
func checkRequiredMembers(path string, node interface{}, problems *[]string) {
	schema, ok := node.(map[string]interface{})
	if !ok {
		return
	}
	properties, _ := schema["properties"].(map[string]interface{})
	if required, present := schema["required"]; present {
		names, isArray := required.([]interface{})
		if !isArray {
			*problems = append(*problems, fmt.Sprintf("%s.required = %s, want absent or an array of strings", path, mustJSON(required)))
		}
		for i, name := range names {
			s, isString := name.(string)
			if !isString {
				*problems = append(*problems, fmt.Sprintf("%s.required[%d] = %s, want a string", path, i, mustJSON(name)))
				continue
			}
			if _, declared := properties[s]; !declared {
				*problems = append(*problems, fmt.Sprintf("%s.required names undeclared property %q", path, s))
			}
		}
	}
	for name, property := range properties {
		checkRequiredMembers(path+".properties."+name, property, problems)
	}
	checkRequiredMembers(path+".items", schema["items"], problems)
	checkRequiredMembers(path+".additionalProperties", schema["additionalProperties"], problems)
	for _, keyword := range []string{"allOf", "anyOf", "oneOf"} {
		branches, _ := schema[keyword].([]interface{})
		for i, branch := range branches {
			checkRequiredMembers(fmt.Sprintf("%s.%s[%d]", path, keyword, i), branch, problems)
		}
	}
}

func mustJSON(v interface{}) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// Every inputSchema advertised by tools/list over the public MCP route must
// carry "required" only as an array of strings. heurchain_space_list takes no
// arguments and used to advertise "required": null.
func TestMCPToolsListRequiredIsAbsentOrStringArray(t *testing.T) {
	f := newRecallFixture(t)
	// Advertise the optional feature-gated tool too, so it is covered.
	f.s.config.Features = map[string]bool{mcpVaultRehydrateFeature: true}
	ts := httptest.NewServer(brokerRoutes(f.s))
	t.Cleanup(ts.Close)

	req, err := http.NewRequest(http.MethodPost, ts.URL+"/mcp/sse", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	req.Header.Set("X-HeurChain-API-Key", "test-key")
	req.Header.Set("X-HeurChain-Tenant", "t1")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools/list: HTTP %d", resp.StatusCode)
	}
	var body struct {
		Result struct {
			Tools []map[string]interface{} `json:"tools"`
		} `json:"result"`
		Error interface{} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	if body.Error != nil {
		t.Fatalf("tools/list error: %v", body.Error)
	}

	seen := map[string]bool{}
	var problems []string
	for _, tool := range body.Result.Tools {
		name, _ := tool["name"].(string)
		seen[name] = true
		schema, ok := tool["inputSchema"].(map[string]interface{})
		if !ok {
			problems = append(problems, fmt.Sprintf("%s: inputSchema is %s, want an object", name, mustJSON(tool["inputSchema"])))
			continue
		}
		if schema["type"] != "object" {
			problems = append(problems, fmt.Sprintf("%s: inputSchema.type = %s, want \"object\"", name, mustJSON(schema["type"])))
		}
		checkRequiredMembers(name+".inputSchema", schema, &problems)
	}
	for _, want := range []string{"heurchain_space_list", "heurchain_memory_list", "heurchain_store", "heurchain_vault_rehydrate"} {
		if !seen[want] {
			problems = append(problems, want+": not advertised by tools/list")
		}
	}
	if len(problems) > 0 {
		t.Fatalf("tools/list advertised %d invalid schema member(s):\n%s", len(problems), strings.Join(problems, "\n"))
	}
}
