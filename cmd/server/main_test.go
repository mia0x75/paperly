package main

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestNewLoggerWritesStructuredJSON(t *testing.T) {
	var output bytes.Buffer
	newLogger(&output).Info("database opened", "path", "paperly.db")

	var record map[string]any
	if err := json.Unmarshal(output.Bytes(), &record); err != nil {
		t.Fatalf("log output is not JSON: %v", err)
	}
	if record["msg"] != "database opened" || record["path"] != "paperly.db" {
		t.Fatalf("unexpected log record: %#v", record)
	}
}
