package main

import (
	"encoding/json"
	"log"
	"net/http"
)

// respondJSONItems writes the bytes respondJSON would write for fields with
// items added under key, but encodes one item at a time. respondJSON encodes a
// whole response in memory first, which for large items costs a multiple of
// what the items themselves occupy. key must sort after every name in fields.
func respondJSONItems[T any](w http.ResponseWriter, fields map[string]interface{}, key string, items []T) {
	head, err := json.Marshal(fields)
	if err != nil {
		log.Printf("json encode error: %v", err)
		return
	}
	name, _ := json.Marshal(key)
	head = append(head[:len(head)-1], ',')
	head = append(append(head, name...), ":["...)

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if _, err := w.Write(head); err != nil {
		log.Printf("json encode error: %v", err)
		return
	}
	for i := range items {
		if i > 0 {
			_, _ = w.Write([]byte{','})
		}
		raw, err := json.Marshal(items[i])
		if err == nil {
			_, err = w.Write(raw)
		}
		if err != nil {
			// The status line is sent, so only a broken connection can still
			// tell the client that this reply is incomplete.
			log.Printf("json encode error: %v", err)
			panic(http.ErrAbortHandler)
		}
	}
	_, _ = w.Write([]byte("]}\n"))
}
