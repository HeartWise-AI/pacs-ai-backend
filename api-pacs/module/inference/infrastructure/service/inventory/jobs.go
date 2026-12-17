package inventory

import "slices"

// Index every selector separately. A legacy artifact name is only a hint,
// never proof of registration ownership. Contradictory inputs stay unassigned.
type index map[key][]*Item

func (idx index) add(m *Item, id string) {
	if id == "" {
		return
	}
	k := key{m.TenantID, id}
	if !slices.Contains(idx[k], m) {
		idx[k] = append(idx[k], m)
	}
}

func (r *Report) addJobs(jobs []Job) error {
	registrations, containers, artifacts := index{}, index{}, index{}
	for _, m := range r.Models {
		registrations.add(m, m.RegistrationID)
		containers.add(m, m.Expected.ContainerID)
		containers.add(m, m.Docker.ContainerID)
		artifacts.add(m, m.Expected.ModelName)
		if m.Registry != nil {
			containers.add(m, m.Registry.ContainerID)
			artifacts.add(m, m.Registry.ModelName)
		}
	}
	for _, owners := range containers {
		if len(owners) > 1 {
			for _, m := range owners {
				m.flag("ambiguous_job_owner")
			}
		}
	}
	for _, j := range jobs {
		if !identifier.MatchString(j.TenantID) || !optional(identifier, j.ModelID, j.ModelName, j.ModelVersion) ||
			!optional(fullID, j.ContainerID) || j.Count < 1 || j.Count > 1_000_000_000 ||
			(j.Status != "RUNNING" && j.Status != "STOPPED") {
			return errInput
		}
		mk := key{j.TenantID, j.ModelID}
		byID := registrations[mk]
		byContainer := containers[key{j.TenantID, j.ContainerID}]
		candidates := make(map[*Item]bool)
		for _, group := range [][]*Item{byID, byContainer} {
			for _, m := range group {
				candidates[m] = true
			}
		}
		if len(byID) == 0 {
			for _, m := range artifacts[mk] {
				candidates[m] = true
			}
		}
		if len(candidates) != 1 || (len(byID) == 0 && len(byContainer) == 0) {
			for m := range candidates {
				m.flag("ambiguous_job_owner")
			}
			r.UnresolvedJobs += j.Count
			r.Complete = false
			continue
		}
		for m := range candidates {
			m.Routes = append(m.Routes, j.Route)
			if j.ModelID != m.RegistrationID || j.ContainerID != m.Expected.ContainerID ||
				j.ModelName != m.Expected.ModelName || j.ModelVersion != m.Expected.ModelVersion {
				m.flag("route_mismatch")
			}
			if !slices.Contains(m.Findings, "pending_recovery") {
				if j.Status == "RUNNING" {
					m.OriginalRunning += j.Count
				} else {
					m.OriginalStopped += j.Count
				}
			}
		}
	}
	return nil
}
