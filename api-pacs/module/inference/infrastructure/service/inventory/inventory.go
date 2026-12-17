// Package inventory reconciles a single site's projected evidence offline.
// It has no transport, environment, credential or runtime control dependencies.
package inventory

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"

	"api-pacs/module/inference/domain/entity"
)

// Snapshot is the operator input contract. Nil sources mean unreadable or
// incomplete. An empty array denotes a successful query with no rows.
type Snapshot struct {
	SchemaVersion        int                              `json:"schemaVersion"`
	SiteID               string                           `json:"siteId"`
	Registry             *entity.ActiveDeploymentRegistry `json:"registry"`
	AcknowledgedRevision string                           `json:"acknowledgedRevision"`
	Evidence             []Evidence                       `json:"evidence"`
	Database             *Database                        `json:"database"`
}

type Evidence struct {
	TenantID          string     `json:"tenantId"`
	RegistrationID    string     `json:"registrationId"`
	Expected          Identity   `json:"expected"`
	SignatureVerified bool       `json:"signatureVerified"`
	LocalOverlay      bool       `json:"localOverlay"`
	Docker            Inspection `json:"docker"`
	Fallback          string     `json:"fallback"`
}

// LocalImageID is the platform configuration digest resolved independently
// from the trusted release manifest. ImageDigest is the registry digest.
type Identity struct {
	ModelName        string `json:"modelName"`
	ModelVersion     string `json:"modelVersion"`
	CatalogVersionID string `json:"catalogVersionId"`
	ImageDigest      string `json:"imageDigest"`
	LocalImageID     string `json:"localImageId"`
	ContainerID      string `json:"containerId"`
}

type Inspection struct {
	ContainerID  string `json:"containerId"`
	LocalImageID string `json:"localImageId"`
	State        string `json:"state"`
}

type Database struct {
	Jobs   []Job   `json:"jobs"`
	Pauses []Pause `json:"pauses"`
}

type Pause struct {
	TenantID       string `json:"tenantId"`
	RegistrationID string `json:"registrationId"`
	Running        int    `json:"running"`
	Stopped        int    `json:"stopped"`
}

type Job struct {
	TenantID string `json:"tenantId"`
	Route
}

type Route struct {
	ModelID      string `json:"modelId"`
	ModelName    string `json:"modelName"`
	ModelVersion string `json:"modelVersion"`
	ContainerID  string `json:"containerId"`
	Status       string `json:"status"`
	Count        int    `json:"count"`
}

type Report struct {
	SchemaVersion        int     `json:"schemaVersion"`
	SiteID               string  `json:"siteId"`
	RegistryRevision     string  `json:"registryRevision"`
	AcknowledgedRevision string  `json:"acknowledgedRevision"`
	Complete             bool    `json:"complete"`
	UnresolvedJobs       int     `json:"unresolvedJobs"`
	Models               []*Item `json:"models"`
}

type Item struct {
	Evidence
	Registry        *entity.ActiveDeployment `json:"registry"`
	Routes          []Route                  `json:"routes"`
	OriginalRunning int                      `json:"originalRunning"`
	OriginalStopped int                      `json:"originalStopped"`
	Findings        []string                 `json:"findings"`
}

var (
	identifier = regexp.MustCompile(`^[A-Za-z0-9._-]{1,160}$`)
	fullID     = regexp.MustCompile(`^[a-f0-9]{64}$`)
	digest     = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	errInput   = errors.New("invalid or unreadable inventory snapshot, check schema and site")
)

func optional(re *regexp.Regexp, fields ...string) bool {
	for _, f := range fields {
		if f != "" && !re.MatchString(f) {
			return false
		}
	}
	return true
}

func (m *Item) flag(reason string) {
	if !slices.Contains(m.Findings, reason) {
		m.Findings = append(m.Findings, reason)
	}
}

func (m *Item) checkIdentity() error {
	e, d, a := m.Expected, m.Docker, m.Registry
	if !optional(identifier, e.ModelName, e.ModelVersion, e.CatalogVersionID) ||
		!optional(fullID, e.ContainerID, d.ContainerID) ||
		!optional(digest, e.ImageDigest, e.LocalImageID, d.LocalImageID) {
		return errInput
	}
	switch m.Fallback {
	case "verified":
	case "unavailable":
		m.flag("fallback_unavailable")
	case "", "unknown":
		m.Fallback = "unknown"
		m.flag("unknown")
	default:
		return errInput
	}
	if !m.SignatureVerified || e.ModelName == "" || e.ModelVersion == "" ||
		e.CatalogVersionID == "" || e.ImageDigest == "" || e.LocalImageID == "" || e.ContainerID == "" {
		m.flag("unknown")
	}
	if m.LocalOverlay {
		m.flag("local_overlay")
	}
	switch d.State {
	case "missing":
		m.flag("missing")
	case "running", "exited", "created":
		if d.ContainerID == "" || d.LocalImageID == "" {
			m.flag("unknown")
		}
		if d.State != "running" {
			m.flag("cold")
		}
	case "", "unknown", "denied", "paused", "dead", "removing", "restarting":
		m.flag("unknown")
	default:
		return errInput
	}
	if different(e.ContainerID, d.ContainerID) {
		m.flag("route_mismatch")
	}
	if different(e.LocalImageID, d.LocalImageID) {
		m.flag("image_mismatch")
	}
	if a == nil || a.State != "READY" {
		m.flag("unknown")
		return nil
	}
	if !optional(identifier, a.ModelName, a.ModelVersion, a.CatalogVersionID) ||
		!optional(fullID, a.ContainerID) || !optional(digest, a.ImageDigest, a.LocalImageID) {
		return errInput
	}
	if a.ImageDigest == "" || a.LocalImageID == "" || a.ContainerID == "" || a.ModelName == "" ||
		a.ModelVersion == "" || a.CatalogVersionID == "" {
		m.flag("unknown")
	}
	if different(e.ImageDigest, a.ImageDigest) || different(e.LocalImageID, a.LocalImageID) ||
		different(d.LocalImageID, a.LocalImageID) {
		m.flag("image_mismatch")
	}
	if different(e.ContainerID, a.ContainerID) || different(d.ContainerID, a.ContainerID) ||
		different(e.ModelName, a.ModelName) || different(e.ModelVersion, a.ModelVersion) ||
		different(e.CatalogVersionID, a.CatalogVersionID) {
		m.flag("route_mismatch")
	}
	return nil
}

func different(a, b string) bool { return a != "" && b != "" && a != b }

// Each index is local to a single site.
type key struct{ tenant, id string }

func reconcile(s Snapshot) (Report, error) {
	r := Report{SchemaVersion: 1, SiteID: s.SiteID, AcknowledgedRevision: s.AcknowledgedRevision, Models: []*Item{}}
	if !optional(fullID, s.AcknowledgedRevision) {
		return Report{}, errInput
	}
	rows := make(map[key]*Item)
	lookup := func(tenant, id string) *Item {
		k := key{tenant, id}
		if rows[k] == nil {
			rows[k] = &Item{Evidence: Evidence{TenantID: tenant, RegistrationID: id}, Routes: []Route{}}
			r.Models = append(r.Models, rows[k])
		}
		return rows[k]
	}
	for _, e := range s.Evidence {
		if rows[key{e.TenantID, e.RegistrationID}] != nil {
			return Report{}, errInput
		}
		lookup(e.TenantID, e.RegistrationID).Evidence = e
	}
	if s.Registry != nil {
		if s.Registry.SchemaVersion != 1 || !optional(fullID, s.Registry.Revision) {
			return Report{}, errInput
		}
		r.RegistryRevision = s.Registry.Revision
		for _, a := range s.Registry.Models {
			m := lookup(a.TenantID, a.RegistrationID)
			if m.Registry != nil {
				return Report{}, errInput
			}
			if a.State == "UNAVAILABLE" {
				// Tombstones may carry a free-form display label.
				a = entity.ActiveDeployment{TenantID: a.TenantID, RegistrationID: a.RegistrationID, State: a.State}
			} else if a.State != "READY" {
				return Report{}, errInput
			}
			m.Registry = &a
		}
	}
	if s.Database != nil {
		for _, p := range s.Database.Pauses {
			m := lookup(p.TenantID, p.RegistrationID)
			if p.Running < 0 || p.Stopped < 0 || slices.Contains(m.Findings, "pending_recovery") {
				return Report{}, errInput
			}
			m.flag("pending_recovery")
			m.OriginalRunning, m.OriginalStopped = p.Running, p.Stopped
		}
	}
	r.Complete = len(r.Models) > 0
	for _, m := range r.Models {
		if !identifier.MatchString(m.TenantID) || !identifier.MatchString(m.RegistrationID) {
			return Report{}, errInput
		}
		if err := m.checkIdentity(); err != nil {
			return Report{}, err
		}
		if s.Database == nil || s.Database.Jobs == nil || s.Database.Pauses == nil {
			m.flag("unknown")
		}
		if r.RegistryRevision == "" || r.AcknowledgedRevision == "" {
			m.flag("unknown")
		} else if r.AcknowledgedRevision != r.RegistryRevision {
			m.flag("unacknowledged")
		}
	}
	if s.Database != nil {
		if err := r.addJobs(s.Database.Jobs); err != nil {
			return Report{}, err
		}
	}
	for _, m := range r.Models {
		if len(m.Findings) == 0 {
			m.flag("verified")
		}
		if len(m.Findings) != 1 || (m.Findings[0] != "verified" && m.Findings[0] != "cold") {
			r.Complete = false
		}
	}
	slices.SortFunc(r.Models, func(a, b *Item) int {
		if a.TenantID != b.TenantID {
			return strings.Compare(a.TenantID, b.TenantID)
		}
		return strings.Compare(a.RegistrationID, b.RegistrationID)
	})
	return r, nil
}

// Run accepts one bounded JSON document. Never echo parser or I/O errors,
// which can include arbitrary fields or private paths.
func Run(site string, in io.Reader, out io.Writer) (bool, error) {
	const limit = 16 << 20
	data, err := io.ReadAll(io.LimitReader(in, limit+1))
	if err != nil || len(data) > limit || !identifier.MatchString(site) {
		return false, errInput
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var s Snapshot
	if dec.Decode(&s) != nil || dec.Decode(new(any)) != io.EOF || s.SchemaVersion != 1 || s.SiteID != site {
		return false, errInput
	}
	r, err := reconcile(s)
	if err != nil {
		return false, err
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(r); err != nil {
		return false, errors.New("inventory output unavailable")
	}
	return r.Complete, nil
}
