package main

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

func TestChartSchema(t *testing.T) {
	chart, err := os.ReadFile("../../" + chartPath)
	if err != nil {
		t.Fatal(err)
	}
	var embedded schema
	if err := json.Unmarshal(chart, &embedded); err != nil {
		t.Fatal(err)
	}
	got, err := refresh(chart, embedded.Definitions)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(chart, got) {
		t.Fatal("unexpected or stale definitions, run just update-helm-schema")
	}
}

func TestRefresh(t *testing.T) {
	chart := []byte(`{"allOf":[{"$ref":"#/definitions/A"},{"$ref":"#/definitions/B"}],"definitions": {"obsolete":true}}`)
	defs := map[string]any{
		"A":      map[string]any{"$ref": "#/definitions/C"},
		"B":      map[string]any{"$ref": "#/definitions/C"},
		"C":      map[string]any{"$ref": "#/definitions/A"},
		"unused": true,
	}
	got, err := refresh(chart, defs)
	if err != nil {
		t.Fatal(err)
	}
	var result schema
	if err := json.Unmarshal(got, &result); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"A": defs["A"], "B": defs["B"], "C": defs["C"]}
	if !reflect.DeepEqual(result.Definitions, want) {
		t.Fatalf("unexpected definitions: %s", got)
	}
	again, err := refresh(got, defs)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, again) {
		t.Fatal("refresh changed its own output")
	}

	for _, ref := range []string{"#/definitions/missing", "https://example.org/schema", "file:///schema"} {
		defs["C"] = map[string]any{"$ref": ref}
		if _, err := refresh(chart, defs); err == nil {
			t.Errorf("accepted %q", ref)
		}
	}
}
