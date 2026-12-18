package genesis

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"time"
)

type campaignChunk struct {
	First, Last uint64
	DurationNS  int64
	Hash, Tail  string
}

type campaignAttestor interface {
	attest(context.Context, WitnessOperation, campaignChunk) (WitnessReceipt, error)
}

func (s *campaignSink) nextChunk() (campaignChunk, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed || s.chunk == nil || s.sequence < s.chunkFirst {
		return campaignChunk{}, errors.New("checkpoint_empty_or_failed")
	}
	c := campaignChunk{First: s.chunkFirst, Last: s.sequence, Hash: "sha256:" + hex.EncodeToString(s.chunk.Sum(nil)), Tail: s.previous}
	s.chunk, s.chunkFirst = sha256.New(), s.sequence+1
	return c, nil
}

func addChunk(h *hash.Hash, p []byte) {
	if *h == nil {
		*h = sha256.New()
	}
	_, _ = (*h).Write(p)
}

func (b *campaignRuntime) manifest() CampaignManifest {
	g := b.o.Campaign.Guard
	_, d := fullCampaignSlots(b.o.Mode, g.controllerOnTarget())
	m := CampaignManifest{Mode: b.o.Mode, Source: g.Source, Platform: g.Platform, Candidate: imageDigest(g.CandidateReference), Config: g.CandidateConfig, Scope: nativeScope(g), AgentPublic: g.Faults.AgentPublic, WitnessPublic: g.Faults.WitnessPublic, DurationNS: int64(d), Build: b.o.Expected, Rubric: semanticRubric}
	m.OnHostLanes = b.o.Campaign.OnHostLanes
	m.ControllerOnTarget = g.controllerOnTarget()
	m.OmittedScenarios = omittedScenarios(m.ControllerOnTarget)
	m.RequestTimeoutNS = int64(b.o.RequestTimeout)
	if b.candidate != nil {
		m.Proof = b.candidate.Digest
	}
	return m
}

func (b *campaignRuntime) attest(ctx context.Context, op WitnessOperation, c campaignChunk) (WitnessReceipt, error) {
	if b.witness == nil {
		return WitnessReceipt{}, liveInvalid("collector")
	}
	campaignStart := op == WitnessStart
	if campaignStart && !b.candidate.assuranceFreshAt(time.Now()) {
		return WitnessReceipt{}, liveInvalid("assurance_freshness")
	}
	r := WitnessRequest{Operation: op, First: c.First, Last: c.Last, Chunk: c.Hash, Tail: c.Tail, DurationNS: c.DurationNS}
	if op == WitnessStart {
		m, _ := json.Marshal(b.manifest())
		r.Chunk = hashLab(m)
	}
	v, e := b.witness.call(ctx, r)
	if e != nil || v.Mode != b.o.Mode {
		return v, liveInvalid("collector")
	}
	if campaignStart {
		at, err := time.Parse(time.RFC3339Nano, v.UTC)
		if err != nil || !b.candidate.assuranceFreshAt(at) {
			return v, liveInvalid("assurance_freshness")
		}
	}
	return v, nil
}
