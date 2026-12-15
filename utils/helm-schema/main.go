// Command helm-schema refreshes the Kubernetes definitions embedded in the Helm chart.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
)

const chartPath = "charts/agent-stack-k8s/values.schema.json"
const source = "https://raw.githubusercontent.com/buildkite/kubernetes-json-schema/2a3d0a751a92b47f1797550f1591ea5f49f331e5/v1.35.0/_definitions.json"

type schema struct {
	Definitions map[string]any `json:"definitions"`
}

func main() {
	chart, err := os.ReadFile(chartPath)
	if err != nil {
		log.Fatal(err)
	}
	resp, err := http.Get(source)
	if err != nil {
		log.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		log.Fatalf("fetching %s: %s", source, resp.Status)
	}
	var upstream schema
	if err := json.NewDecoder(resp.Body).Decode(&upstream); err != nil {
		log.Fatal(err)
	}
	updated, err := refresh(chart, upstream.Definitions)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(chartPath, updated, 0644); err != nil {
		log.Fatal(err)
	}
}

func refresh(chart []byte, definitions map[string]any) ([]byte, error) {
	var root map[string]any
	if err := json.Unmarshal(chart, &root); err != nil {
		return nil, err
	}
	delete(root, "definitions")
	used := make(map[string]any)
	var visit func(any) error
	visit = func(node any) error {
		switch v := node.(type) {
		case []any:
			for _, item := range v {
				if err := visit(item); err != nil {
					return err
				}
			}
		case map[string]any:
			for key, value := range v {
				if key == "$ref" {
					ref, _ := value.(string)
					name, local := strings.CutPrefix(ref, "#/definitions/")
					def, found := definitions[name]
					if !local || !found {
						return fmt.Errorf("unresolved or external $ref: %v", value)
					}
					if _, seen := used[name]; seen {
						continue
					}
					used[name] = def
					value = def
				}
				if err := visit(value); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := visit(root); err != nil {
		return nil, err
	}

	// Replace only the generated object to preserve the hand-written schema's formatting.
	var old struct {
		Definitions json.RawMessage `json:"definitions"`
	}
	if err := json.Unmarshal(chart, &old); err != nil {
		return nil, err
	}
	block, err := json.MarshalIndent(used, "  ", "  ")
	if err != nil {
		return nil, err
	}
	prefix := []byte(`"definitions": `)
	before, after, ok := bytes.Cut(chart, append(prefix, old.Definitions...))
	if !ok {
		return nil, fmt.Errorf("expected a top-level %sobject", prefix)
	}
	return bytes.Join([][]byte{before, prefix, block, after}, nil), nil
}
