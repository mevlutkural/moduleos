package genesis

import "sort"

type CleanupDeficit struct {
	Application string   `json:"application,omitempty"`
	ID          string   `json:"id,omitempty"`
	Missing     []string `json:"missing"`
}

func (c *cleanupFacts) deficits(native bool) []CleanupDeficit {
	var result []CleanupDeficit
	var global []string
	if !native {
		global = append(global, "native_finalize")
	}
	if !c.marker {
		global = append(global, "marker_absent")
	}
	if len(c.apps) < 13 {
		global = append(global, "minimum_app_identities")
	}
	if len(global) != 0 {
		result = append(result, CleanupDeficit{Missing: global})
	}
	keys := make([]string, 0, len(c.apps))
	for k := range c.apps {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		f := c.apps[key]
		var missing []string
		if !f.Deleted {
			missing = append(missing, "delete_acknowledged_at_current_generation")
		}
		if !f.Missing {
			missing = append(missing, "api_404_after_delete")
		}
		if !f.Absent {
			missing = append(missing, "signed_runtime_absent")
		}
		if len(missing) != 0 {
			result = append(result, CleanupDeficit{Application: f.Name, ID: f.ID, Missing: missing})
		}
	}
	return result
}

type cleanupFact struct {
	Name, ID                 string
	Generation               int64
	DeleteGeneration         int64
	Deleted, Missing, Absent bool
}
type cleanupFacts struct {
	apps   map[string]*cleanupFact
	marker bool
}

func (c *cleanupFacts) remember(name, id string, generation int64) {
	if c.apps == nil {
		c.apps = map[string]*cleanupFact{}
	}
	k := name + "|" + id
	if c.apps[k] == nil {
		c.apps[k] = &cleanupFact{Name: name, ID: id, Generation: generation}
	} else {
		c.apps[k].Generation = max(c.apps[k].Generation, generation)
	}
}
func (c *cleanupFacts) api(p *APIProof) {
	if p.App != nil {
		f := c.apps[p.Name+"|"+p.App.ID]
		if f != nil && (f.Missing || f.Absent || f.Deleted && p.App.State != "deleting" && p.App.Generation > f.DeleteGeneration) {
			f.Deleted = false
			f.Missing = false
			f.Absent = false
			c.marker = false
		}
		if p.App.State != "deleting" {
			c.remember(p.Name, p.App.ID, p.App.Generation)
		}
	}
	if p.Action == "delete" && p.HTTP == 202 {
		if f := c.apps[p.Name+"|"+p.IfMatch.ID]; f != nil && f.Generation == p.IfMatch.Generation {
			f.Deleted = true
			f.DeleteGeneration = p.IfMatch.Generation
		}
	}
	if p.Action == "read" && p.HTTP == 404 {
		for _, f := range c.apps {
			if f.Name == p.Name && f.Deleted {
				f.Missing = true
			}
		}
	}
}
func (c *cleanupFacts) lab(p *LabReceipt, run string) {
	if p == nil || p.Target == nil {
		return
	}
	t := p.Target
	if p.Action == LabApplication || p.Action == LabMarkerRead || p.Action == LabMarkerSeed {
		if f := c.apps[t.Name+"|"+t.ID]; f != nil && (f.Missing || f.Absent || f.Deleted && t.Generation > f.DeleteGeneration) {
			f.Deleted = false
			f.Missing = false
			f.Absent = false
			c.marker = false
		}
		c.remember(t.Name, t.ID, t.Generation)
	}
	if p.Observation.Absent {
		if f := c.apps[t.Name+"|"+t.ID]; f != nil && f.Deleted && f.Missing && t.Generation == f.DeleteGeneration {
			if p.Action == LabAbsent || p.Action == LabNoRuntime {
				f.Absent = true
			}
			if p.Action == LabMarkerCleanup && t.Name == run+"-marker" && f.Absent {
				c.marker = true
			}
		}
	}
}
func (c *cleanupFacts) complete() bool {
	if !c.marker || len(c.apps) < 13 {
		return false
	}
	for _, f := range c.apps {
		if !f.Deleted || !f.Missing || !f.Absent {
			return false
		}
	}
	return true
}

// A scenario that acknowledged its own deletions must finish their evidence
// before returning. Other run-owned apps remain in the final cleanup ledger.
type scenarioCleanup struct {
	facts          cleanupFacts
	deletes        map[string]bool
	firstViolation uint64
}

func (c *scenarioCleanup) observe(e CampaignEvent, run string) {
	if e.Type == "scenario_started" {
		c.deletes = make(map[string]bool)
	}
	if e.API != nil {
		c.facts.api(e.API)
		if e.API.Action == "delete" && e.API.HTTP == 202 && c.deletes != nil {
			c.deletes[e.API.Name+"|"+e.API.IfMatch.ID] = true
		}
	}
	c.facts.lab(e.Lab, run)
	if e.State != nil {
		c.facts.lab(e.State.Runtime, run)
	}
	if e.Live != nil {
		c.facts.lab(e.Live.Lab, run)
	}
	if e.Type == "scenario_finished" {
		for k := range c.deletes {
			f := c.facts.apps[k]
			if c.firstViolation == 0 && (f == nil || !f.Deleted || !f.Missing || !f.Absent) {
				c.firstViolation = e.Sequence
			}
		}
		c.deletes = nil
	}
}
