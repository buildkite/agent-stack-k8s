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
	got, checksum, err := refresh(chartSource, embedded.Definitions)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(chart, got) {
		t.Fatal("chart schema is out of date, run just update-helm-schema")
	}
	want, err := os.ReadFile("../../" + checksumPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(checksum, want) {
		t.Fatal("Kubernetes definitions or pinned source changed, run just update-helm-schema")
	}
}

func TestRefresh(t *testing.T) {
	chart := []byte(`{"allOf":[{"$ref":"#/definitions/A"},{"$ref":"#/definitions/B"}]}`)
	defs := map[string]any{
		"A":      map[string]any{"$ref": "#/definitions/C"},
		"B":      map[string]any{"$ref": "#/definitions/C"},
		"C":      map[string]any{"$ref": "#/definitions/A"},
		"unused": true,
	}
	got, _, err := refresh(chart, defs)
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
	again, _, err := refresh(chart, defs)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, again) {
		t.Fatal("refresh produced different output for the same input")
	}

	for _, ref := range []string{"#/definitions/missing", "https://example.org/schema", "file:///schema"} {
		defs["C"] = map[string]any{"$ref": ref}
		if _, _, err := refresh(chart, defs); err == nil {
			t.Errorf("accepted %q", ref)
		}
	}
}
