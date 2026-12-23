package dockerinference

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"testing"

	types "api-pacs/infrastructures/providers/api/dockerinference/types"
)

// The keys study-service adds to stored results, shared with
// scripts/tests/test_report_chain.py, which checks that each model accepts what
// is sent here.
const (
	inferenceModelsRoot = "../../../../../inference-models"
	platformKeysFile    = inferenceModelsRoot + "/tests/report_chain/platform_result_keys.json"
)

var reportRoutePattern = regexp.MustCompile(`@\w+\.post\(\s*["']/inference/render-report["']`)

type platformResultKeys struct {
	Keys []struct {
		Key          string          `json:"key"`
		Models       []string        `json:"models"`
		APIPacs      string          `json:"apiPacs"`
		SchemaPrefix string          `json:"schemaPrefix"`
		Example      json.RawMessage `json:"example"`
	} `json:"keys"`
	FilterCases []struct {
		Name   string          `json:"name"`
		Stored json.RawMessage `json:"stored"`
		Sent   json.RawMessage `json:"sent"`
	} `json:"filterCases"`
}

func readJSONFile(t *testing.T, path string, target any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, target); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// resultSentToModel returns the "result" the model container receives.
func resultSentToModel(t *testing.T, stored json.RawMessage) json.RawMessage {
	t.Helper()
	var sent types.RenderReportRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Errorf("body: %v", err)
		}
		_, _ = w.Write([]byte(`{"success":true,"data":{"htmlBase64":"PGgxPg=="}}`))
	}))
	defer server.Close()
	if _, err := (&DockerInferenceAPI{Addresses: serverAddresses(server)}).RenderReport(context.Background(), testContainerName,
		types.RenderReportRequest{Result: stored}, 1024); err != nil {
		t.Fatal(err)
	}
	return sent.Result
}

// sameJSON compares numbers by their text, so a rounded number is a difference.
func sameJSON(t *testing.T, left, right json.RawMessage) bool {
	t.Helper()
	decode := func(raw json.RawMessage) any {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if _, err := decoder.Token(); err != io.EOF {
			t.Fatalf("more than one JSON value: %s", raw)
		}
		return value
	}
	return reflect.DeepEqual(decode(left), decode(right))
}

func TestRenderReportFollowsTheSharedFilterCases(t *testing.T) {
	var contract platformResultKeys
	readJSONFile(t, platformKeysFile, &contract)
	if len(contract.FilterCases) == 0 {
		t.Fatal("no filter cases")
	}
	for _, tt := range contract.FilterCases {
		t.Run(tt.Name, func(t *testing.T) {
			if got := resultSentToModel(t, tt.Stored); !sameJSON(t, got, tt.Sent) {
				t.Fatalf("sent %s, want %s", got, tt.Sent)
			}
		})
	}
}

// The Python copy of the filter reads the keys and prefixes from the shared
// file; the filter here has its own. They must say the same.
func TestTheSharedKeysDescribeThisFilter(t *testing.T) {
	var contract platformResultKeys
	readJSONFile(t, platformKeysFile, &contract)
	removed := map[string]string{}
	for _, entry := range contract.Keys {
		switch entry.APIPacs {
		case "removed":
			removed[entry.Key] = entry.SchemaPrefix
		case "forwarded":
			if entry.SchemaPrefix != "" {
				t.Errorf("%s: a forwarded key has no schemaPrefix", entry.Key)
			}
		default:
			t.Errorf(`%s: apiPacs is %q, want "removed" or "forwarded"`, entry.Key, entry.APIPacs)
		}
	}
	if want := map[string]string{"qc": inputQCSchemaPrefix}; !reflect.DeepEqual(removed, want) {
		t.Fatalf("the shared file says api-pacs removes %v, withoutInputQC removes %v", removed, want)
	}
}

// Every model with a report endpoint must receive its own result back, plus the
// forwarded keys it is known to accept, whatever study-service added to it.
func TestRenderReportSendsEachModelItsOwnResult(t *testing.T) {
	var contract platformResultKeys
	readJSONFile(t, platformKeysFile, &contract)
	checked := 0
	err := filepath.WalkDir(inferenceModelsRoot, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || entry.Name() != "main.py" {
			return err
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !reportRoutePattern.Match(source) {
			return nil
		}
		checked++
		directory := filepath.Dir(path)
		name, _ := filepath.Rel(inferenceModelsRoot, directory)
		t.Run(filepath.ToSlash(name), func(t *testing.T) {
			var info struct {
				ModelName string `json:"modelName"`
			}
			readJSONFile(t, filepath.Join(directory, "data", "model_info.json"), &info)
			var openapi struct {
				Paths map[string]struct {
					Post struct {
						RequestBody struct {
							Content map[string]struct {
								Example struct {
									Result map[string]json.RawMessage `json:"result"`
								} `json:"example"`
							} `json:"content"`
						} `json:"requestBody"`
					} `json:"post"`
				} `json:"paths"`
			}
			readJSONFile(t, filepath.Join(directory, "docs", "openapi.json"), &openapi)
			stored := openapi.Paths["/inference/render-report"].Post.RequestBody.Content["application/json"].Example.Result
			if len(stored["predictions"]) == 0 {
				t.Fatal("docs/openapi.json has no render-report request example")
			}
			want := map[string]json.RawMessage{}
			for key, value := range stored {
				want[key] = value
			}
			for _, added := range contract.Keys {
				if !slices.Contains(added.Models, "*") && !slices.Contains(added.Models, info.ModelName) {
					continue
				}
				stored[added.Key] = added.Example
				if added.APIPacs == "forwarded" {
					want[added.Key] = added.Example
				}
			}
			storedJSON, _ := json.Marshal(stored)
			wantJSON, _ := json.Marshal(want)
			if got := resultSentToModel(t, storedJSON); !sameJSON(t, got, wantJSON) {
				var keys map[string]json.RawMessage
				_ = json.Unmarshal(got, &keys)
				sentKeys := make([]string, 0, len(keys))
				for key := range keys {
					sentKeys = append(sentKeys, key)
				}
				slices.Sort(sentKeys)
				t.Fatalf("the model does not receive the result it wrote; top-level keys sent: %v", sentKeys)
			}
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("no model with a report endpoint was found")
	}
}
