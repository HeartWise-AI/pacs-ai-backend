package inventory

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
)

func fixture(t *testing.T) Snapshot {
	t.Helper()
	raw, err := os.ReadFile("testdata/site.json")
	if err != nil {
		t.Fatal(err)
	}
	var s Snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func inspect(t *testing.T, s Snapshot) Report {
	t.Helper()
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	ok, err := Run(s.SiteID, bytes.NewReader(data), &out)
	if err != nil {
		t.Fatal(err)
	}
	var r Report
	if err := json.Unmarshal(out.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	if r.Complete != ok || r.SiteID != s.SiteID || len(r.Models) == 0 {
		t.Fatal("unexpected report scope, completeness or rows")
	}
	return r
}

func TestOperatorExample(t *testing.T) {
	input, err := os.ReadFile("testdata/site.json")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/report.json")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	ok, err := Run("site-a", bytes.NewReader(input), &out)
	if err != nil || !ok {
		t.Fatalf("expected verified sample: %v %s", err, out.String())
	}
	var actual, expected any
	if json.Unmarshal(out.Bytes(), &actual) != nil || json.Unmarshal(want, &expected) != nil {
		t.Fatal("invalid sample JSON")
	}
	a, _ := json.Marshal(actual)
	b, _ := json.Marshal(expected)
	if !bytes.Equal(a, b) {
		t.Fatalf("operator example out of date: %s", a)
	}
}

func TestObservations(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Snapshot)
		want string
	}{
		{"stopped", func(s *Snapshot) { s.Evidence[0].Docker.State = "exited" }, "cold"},
		{"absent", func(s *Snapshot) { s.Evidence[0].Docker = Inspection{State: "missing"} }, "missing"},
		{"access denied", func(s *Snapshot) { s.Evidence[0].Docker = Inspection{State: "denied"} }, "unknown"},
		{"database denied", func(s *Snapshot) { s.Database = nil }, "unknown"},
		{"no registry", func(s *Snapshot) { s.Registry = nil }, "unknown"},
		{"no independent baseline", func(s *Snapshot) { s.Evidence = nil }, "unknown"},
		{"incomplete job read", func(s *Snapshot) { s.Database.Jobs = nil }, "unknown"},
		{"no signature evidence", func(s *Snapshot) { s.Evidence[0].SignatureVerified = false }, "unknown"},
		{"unavailable registry", func(s *Snapshot) { s.Registry.Models[0].State = "UNAVAILABLE" }, "unknown"},
		{"patched", func(s *Snapshot) { s.Evidence[0].LocalOverlay = true }, "local_overlay"},
		{"same version different image", func(s *Snapshot) {
			s.Evidence[0].Docker.LocalImageID = "sha256:" + strings.Repeat("9", 64)
		}, "image_mismatch"},
		{"registry drift", func(s *Snapshot) {
			s.Registry.Models[0].ImageDigest = "sha256:" + strings.Repeat("8", 64)
		}, "image_mismatch"},
		{"stale acknowledgement", func(s *Snapshot) { s.AcknowledgedRevision = strings.Repeat("0", 64) }, "unacknowledged"},
		{"wrong model", func(s *Snapshot) { s.Database.Jobs[0].ModelName = "Other" }, "route_mismatch"},
		{"stale job", func(s *Snapshot) { s.Database.Jobs[0].ModelVersion = "0.9.0" }, "route_mismatch"},
		{"missing fallback", func(s *Snapshot) { s.Evidence[0].Fallback = "unavailable" }, "fallback_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fixture(t)
			tc.edit(&s)
			r := inspect(t, s)
			if !slices.Contains(r.Models[0].Findings, tc.want) || r.Complete != (tc.want == "cold") {
				t.Fatalf("expected %s, got %+v", tc.want, r)
			}
		})
	}
}

func TestPendingPausePreservesOriginalStates(t *testing.T) {
	s := fixture(t)
	s.Database.Pauses = []Pause{{TenantID: "team", RegistrationID: "reg", Running: 2, Stopped: 1}}
	s.Database.Jobs[0].Status = "STOPPED"
	r := inspect(t, s)
	m := r.Models[0]
	if r.Complete || !slices.Contains(m.Findings, "pending_recovery") || m.OriginalRunning != 2 || m.OriginalStopped != 1 {
		t.Fatalf("lost the saved run states: %+v", r)
	}
}

func TestAmbiguousAndUnownedJobs(t *testing.T) {
	s := fixture(t)
	b := s.Evidence[0]
	b.RegistrationID = "other"
	b.Expected.ContainerID = strings.Repeat("4", 64)
	b.Docker.ContainerID = b.Expected.ContainerID
	s.Evidence = append(s.Evidence, b)
	s.Database.Jobs[0].ModelID = b.RegistrationID // container still belongs to reg
	r := inspect(t, s)
	if r.Complete || len(r.Models) != 2 || r.UnresolvedJobs != 1 {
		t.Fatalf("expected one ambiguous job: %+v", r)
	}
	for _, m := range r.Models {
		if len(m.Routes) != 0 || !slices.Contains(m.Findings, "ambiguous_job_owner") {
			t.Fatal("ambiguous job assigned")
		}
	}
	s.Database.Jobs[0].TenantID = "another-tenant"
	r = inspect(t, s)
	if r.Complete || r.UnresolvedJobs != 1 || len(r.Models[1].Routes) != 0 {
		t.Fatal("job crossed tenant boundary")
	}
}

func TestSiteIsolationAndStrictInput(t *testing.T) {
	s := fixture(t)
	s.SiteID = "site-b"
	s.Evidence[0].LocalOverlay = true
	r := inspect(t, s)
	if !slices.Contains(r.Models[0].Findings, "local_overlay") || !inspect(t, fixture(t)).Complete {
		t.Fatal("same tenant and registration at two sites contaminated each other")
	}
	other, _ := json.Marshal(s)
	s.SiteID = "site-a"
	s.Evidence = append(s.Evidence, s.Evidence[0])
	duplicate, _ := json.Marshal(s)
	for _, input := range []string{string(other), string(duplicate), "{}{}", "{", `{"siteId":"site-a","token":"must-not-escape"}`} {
		var out bytes.Buffer
		if _, err := Run("site-a", strings.NewReader(input), &out); err == nil || out.Len() != 0 || strings.Contains(err.Error(), "must-not-escape") {
			t.Fatal("unsafe input accepted or disclosed")
		}
	}
}

// Run has no infrastructure client or output other than the supplied writer.
type deniedReader struct{}

func (deniedReader) Read([]byte) (int, error) { return 0, errors.New("private error detail") }
func (deniedReader) Write([]byte) (int, error) { panic("mutated input") }

func TestInputErrorsAreRedacted(t *testing.T) {
	ok, err := Run("site-a", deniedReader{}, io.Discard)
	if ok || err == nil || strings.Contains(err.Error(), "private") {
		t.Fatal("read failure must be explicit and sanitized")
	}
}

func TestTenantIsolationWithSharedRegistrationID(t *testing.T) {
	s := fixture(t)
	second := s.Evidence[0]
	second.TenantID = "second"
	second.Expected.ContainerID = strings.Repeat("6", 64)
	second.Docker.ContainerID = second.Expected.ContainerID
	s.Evidence = append(s.Evidence, second)
	active := s.Registry.Models[0]
	active.TenantID, active.ContainerID = second.TenantID, second.Expected.ContainerID
	s.Registry.Models = append(s.Registry.Models, active)
	job := s.Database.Jobs[0]
	job.TenantID, job.ContainerID, job.Status, job.Count = second.TenantID, active.ContainerID, "STOPPED", 3
	s.Database.Jobs = append(s.Database.Jobs, job)
	r := inspect(t, s)
	if !r.Complete || len(r.Models) != 2 || r.Models[0].TenantID != "second" ||
		r.Models[0].OriginalStopped != 3 || r.Models[0].OriginalRunning != 0 ||
		r.Models[1].OriginalRunning != 1 || r.Models[1].OriginalStopped != 0 {
		t.Fatalf("overlapping registration IDs leaked across tenants: %+v", r)
	}
}

func TestDeniedSourcesAndEmptyScopeCannotReportSuccess(t *testing.T) {
	for _, data := range []string{
		`{"schemaVersion":1,"siteId":"site-a","registry":null,"database":null}`,
		`{"schemaVersion":1,"siteId":"site-a","evidence":[],"database":{"jobs":[],"pauses":[]}}`,
	} {
		var out bytes.Buffer
		ok, err := Run("site-a", strings.NewReader(data), &out)
		if ok || err != nil || !strings.Contains(out.String(), `"complete": false`) {
			t.Fatal("empty scope reported success or omitted the incomplete report")
		}
	}
}

func TestUnavailableDisplayLabelIsNeverExported(t *testing.T) {
	s := fixture(t)
	s.Registry.Models[0].State = "UNAVAILABLE"
	s.Registry.Models[0].ModelName = "do not export this free-form label"
	r := inspect(t, s)
	if r.Complete || r.Models[0].Registry.ModelName != "" {
		t.Fatal("unavailable registry entry leaked a display label")
	}
}

func TestUntrustedInputDoesNotReachDiagnostics(t *testing.T) {
	s := fixture(t)
	s.Evidence[0].Fallback = "sensitive value"
	raw, _ := json.Marshal(s)
	for _, data := range []string{
		string(raw),
		`{"schemaVersion":1,"siteId":"site-a","database":{"rawSecret":"sensitive value"}}`,
		`{"schemaVersion":1,"siteId":"site-a"} {"secret":"sensitive value"}`,
	} {
		var out bytes.Buffer
		ok, err := Run("site-a", strings.NewReader(data), &out)
		if ok || err == nil || out.Len() != 0 || strings.Contains(err.Error(), "sensitive") {
			t.Fatal("expected sanitized input rejection")
		}
	}
}
