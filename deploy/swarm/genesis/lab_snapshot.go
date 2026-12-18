package genesis

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
)

// applicationSnapshot observes a run-owned registry fixture without requiring
// a failed desired deployment to converge. It never mutates or retries a task.
func (h *labHost) applicationSnapshot(ctx context.Context, r LabRequest, o LabObservation) (LabObservation, string) {
	s, err := h.cli.ServiceInspect(ctx, "moduleos_"+r.Application, client.ServiceInspectOptions{})
	if errdefs.IsNotFound(err) {
		old := h.services[r.AppID]
		if old == "" {
			return o, "resource_missing"
		}
		containers, e := h.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", "com.docker.swarm.service.id="+old)})
		if e != nil {
			return o, "transport"
		}
		if len(containers.Items) != 0 {
			return o, "not_converged"
		}
		o.Absent = true
		return o, "ok"
	}
	if err != nil {
		return o, "transport"
	}
	service := s.Service
	if service.ID == "" || service.Spec.Name != "moduleos_"+r.Application || service.Spec.Labels["moduleos.managed"] != "true" || service.Spec.Labels["moduleos.app.id"] != r.AppID {
		return o, "owner_mismatch"
	}
	gen, err := strconv.ParseInt(service.Spec.Labels["moduleos.generation"], 10, 64)
	if err != nil || gen < 1 || gen > r.Generation || strconv.FormatInt(gen, 10) != service.Spec.Labels["moduleos.generation"] || service.Spec.TaskTemplate.ContainerSpec == nil || service.Spec.Mode.Replicated == nil || service.Spec.Mode.Replicated.Replicas == nil || *service.Spec.Mode.Replicated.Replicas > 2 {
		return o, "fixture_mismatch"
	}
	config := ""
	for _, fixture := range []struct{ ref, config string }{{h.g.FixtureA, h.g.FixtureConfigA}, {h.g.FixtureB, h.g.FixtureConfigB}} {
		if imageDigest(service.Spec.TaskTemplate.ContainerSpec.Image) == imageDigest(fixture.ref) {
			config = fixture.config
		}
	}
	if h.g.Faults != nil && imageDigest(service.Spec.TaskTemplate.ContainerSpec.Image) == imageDigest(h.g.Faults.UncachedImage) {
		config = h.g.Faults.UncachedConfig
	}
	if config == "" {
		return o, "fixture_mismatch"
	}
	tasks, err := h.cli.TaskList(ctx, client.TaskListOptions{Filters: client.Filters{}.Add("service", service.ID)})
	if err != nil {
		return o, "transport"
	}
	identities := []string{}
	seen := map[string]bool{}
	for _, task := range tasks.Items {
		if task.ID == "" || seen[task.ID] || task.ServiceID != service.ID {
			return o, "owner_mismatch"
		}
		seen[task.ID] = true
		// State transitions are effects too; hashes include identity/spec/state,
		// not mutable observation timestamps or raw errors in public evidence.
		b, _ := json.Marshal(struct {
			ID             string
			Spec           swarm.TaskSpec
			Desired, State swarm.TaskState
			Container      string
		}{task.ID, task.Spec, task.DesiredState, task.Status.State, taskContainer(task)})
		identities = append(identities, hashLab(b))
		if task.Status.State == swarm.TaskStateRunning {
			o.Running++
		}
	}
	if o.Running > 2 {
		return o, "fixture_mismatch"
	}
	sort.Strings(identities)
	b, _ := json.Marshal(identities)
	spec, _ := json.Marshal(service.Spec)
	o.Service = hashLab([]byte(service.ID))
	o.Spec = hashLab(spec)
	o.Task = hashLab(b)
	o.Image = config
	o.Generation = gen
	o.Desired = int(*service.Spec.Mode.Replicated.Replicas)
	return o, "ok"
}

func taskContainer(t swarm.Task) string {
	if t.Status.ContainerStatus == nil {
		return ""
	}
	return t.Status.ContainerStatus.ContainerID
}

func validRuntimeSnapshot(o LabObservation) bool {
	if o.Absent {
		return o.Service == "" && o.Spec == "" && o.Task == "" && o.Image == "" && o.Generation == 0 && o.Desired == 0 && o.Running == 0 && o.Container == ""
	}
	return digest.MatchString(o.Service) && digest.MatchString(o.Spec) && digest.MatchString(o.Task) && digest.MatchString(o.Image) && o.Generation > 0 && o.Desired >= 0 && o.Desired <= 2 && o.Running >= 0 && o.Running <= 2 && (o.Container == "" || digest.MatchString(o.Container))
}

func sameRuntimeSnapshot(a, b LabObservation) bool {
	return validRuntimeSnapshot(a) && validRuntimeSnapshot(b) && a.Service == b.Service && a.Spec == b.Spec && a.Task == b.Task && a.Image == b.Image && a.Generation == b.Generation && a.Desired == b.Desired && a.Running == b.Running && a.Container == b.Container && a.Absent == b.Absent
}
