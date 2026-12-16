// Command helm-schema generates the Helm values schema with local Kubernetes definitions.
package main

import (
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

const chartPath = "charts/agent-stack-k8s/values.schema.json"
const checksumPath = "utils/helm-schema/definitions.sha256"
const source = "https://raw.githubusercontent.com/buildkite/kubernetes-json-schema/2a3d0a751a92b47f1797550f1591ea5f49f331e5/v1.35.0/_definitions.json"

//go:embed values.schema.json
var chartSource []byte

type schema struct {
	Definitions map[string]any `json:"definitions"`
}

func main() {
	client := http.Client{Timeout: 30 * time.Second}
	resp, err := client.Get(source)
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
	updated, checksum, err := refresh(chartSource, upstream.Definitions)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(chartPath, updated, 0644); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(checksumPath, checksum, 0644); err != nil {
		log.Fatal(err)
	}
}

func refresh(chart []byte, definitions map[string]any) (updated, checksum []byte, err error) {
	var root map[string]any
	if err := json.Unmarshal(chart, &root); err != nil {
		return nil, nil, err
	}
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
		return nil, nil, err
	}

	defs, err := json.Marshal(used)
	if err != nil {
		return nil, nil, err
	}
	root["definitions"] = json.RawMessage(defs)
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	checksum = fmt.Appendf(nil, "# Source: %s\n%x\n", source, sha256.Sum256(defs))
	return append(data, '\n'), checksum, nil
}
