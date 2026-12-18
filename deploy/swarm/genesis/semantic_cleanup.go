package genesis

import (
	"sort"
	"time"
)

// Transcripts from before this time contain no project observations. Their
// controller also waited for every 404, but the reader can only trust that.
var projectProofRequired = time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)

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
	if !c.projectsGone() {
		global = append(global, "project_404_after_delete")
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
	apps     map[string]*cleanupFact
	marker   bool
	projects map[string]*cleanupProject // by slug; only projects of this run
	observed time.Time                  // the latest signed runtime observation
}

// cleanupProject is a project that this run created. The built-in root project,
// which the replay case uses, has no create record and stays.
type cleanupProject struct {
	id, workload            string // the second from an application inside it
	verified, deleted, gone bool
}

// live records the intent and the UUID of every project that the run creates.
func (c *cleanupFacts) live(r *LiveEvent, run string) {
	if r == nil || !recoveryProject(run, r.Application) {
		return
	}
	if c.projects == nil {
		c.projects = map[string]*cleanupProject{}
	}
	switch p := c.projects[r.Application]; {
	case r.Kind == "intent" && p == nil:
		c.projects[r.Application] = &cleanupProject{}
	case r.Kind == "created" && p != nil:
		p.id = r.AppID
	}
}

// project needs the UUID, then the deletion, then a 404. While the deletion
// runs, the project is still readable under the same UUID.
func (c *cleanupFacts) project(r *APIProof) {
	p := c.projects[r.Name]
	if p == nil {
		return
	}
	switch {
	case r.Action == "project_read" && r.HTTP == 200:
		p.verified = p.id != "" && r.Target == p.id
		if !p.verified || p.gone {
			p.deleted, p.gone = false, false
		}
	case r.Action == "project_delete" && r.HTTP == 202:
		p.deleted = p.verified
	case r.Action == "project_read" && r.HTTP == 404:
		p.gone = p.deleted
	}
}
func (c *cleanupFacts) projectsGone() bool {
	if c.observed.Before(projectProofRequired) {
		return true
	}
	for _, p := range c.projects {
		if !p.gone || p.workload != p.id {
			return false
		}
	}
	return len(c.projects) == 4 // the preparation creates p0 to p3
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
	c.project(p)
	if p.App != nil {
		// The workload application p0a1 belongs to the project p0.
		if n := len(p.Name) - 2; n > 0 && p.Name[n] == 'a' && c.projects[p.Name[:n]] != nil {
			c.projects[p.Name[:n]].workload = p.App.Project
		}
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
	if p == nil {
		return
	}
	if at, e := time.Parse(time.RFC3339Nano, p.Observation.ObservedUTC); e == nil && at.After(c.observed) {
		c.observed = at
	}
	if p.Target == nil {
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
	if !c.marker || len(c.apps) < 13 || !c.projectsGone() {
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
		c.facts.live(e.Live, run)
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
