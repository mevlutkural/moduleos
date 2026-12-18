package genesis

import (
	"context"
	"errors"
	"time"
)

const directCanary ProbeID = "direct_canary"
const ingressCanary ProbeID = "ingress_canary"

func (b *campaignRuntime) canaryRow(ctx context.Context, ingress bool) ControllerRow {
	p := directCanary
	if ingress {
		p = ingressCanary
	}
	startProbeCapture(ctx, p)
	start := time.Now()
	e := b.canary(ctx, ingress)
	r := ControllerRow{Lane: ProbeLane, Probe: p, Status: "healthy", HTTP: 200, LatencyNS: int64(time.Since(start))}
	if e != nil {
		r.HTTP = 0
		var f *liveFailure
		if errors.As(e, &f) {
			r.Status = "identity_mismatch"
		} else {
			r.Status = string(requestFailure(ctx, e))
		}
	}
	return capturedObservation(ctx, r)
}

func validCampaignJobRows(j controllerJob, rows []ControllerRow) bool {
	if j.lane != ProbeLane || len(rows) != 5 {
		return validControllerJobRows(j, rows)
	}
	if !validControllerJobRows(j, rows[:3]) {
		return false
	}
	return validControllerRow(rows[3]) && validControllerRow(rows[4]) && rows[3].Lane == ProbeLane && rows[4].Lane == ProbeLane && rows[3].Probe == directCanary && rows[4].Probe == ingressCanary
}
