package genesis

import (
	"encoding/json"
	"errors"
	"io"
	"testing"
)

func TestDiskPressureWritesUntilServerRejects(t *testing.T) {
	// 33 is the first write the v16 campaign never attempted; 76 is the latest
	// rejection seen when the real store was driven through a full WAL cycle.
	for _, rejectAt := range []int{1, 26, 33, 76, pressureWrites} {
		for _, code := range []int{500, 503} {
			calls := 0
			if e := untilWriteRejected(func(entries int) (int, error) {
				calls++
				if entries != calls {
					t.Fatalf("entries=%d call=%d", entries, calls)
				}
				if entries == rejectAt {
					return code, nil
				}
				return 202, nil
			}); e != nil || calls != rejectAt {
				t.Fatalf("reject at %d: calls=%d err=%v", rejectAt, calls, e)
			}
		}
	}
}

func TestDiskPressureNeverPassesWithoutRejection(t *testing.T) {
	calls := 0
	if e := untilWriteRejected(func(int) (int, error) { calls++; return 202, nil }); e == nil || calls != pressureWrites {
		t.Fatalf("accepted writes passed: calls=%d err=%v", calls, e)
	}
	for _, code := range []int{200, 400, 409, 413, 422, 502} {
		if e := untilWriteRejected(func(int) (int, error) { return code, nil }); e == nil {
			t.Fatalf("status %d passed as a write failure", code)
		}
	}
	want := errors.New("stop")
	if e := untilWriteRejected(func(int) (int, error) { return 500, want }); !errors.Is(e, want) {
		t.Fatalf("error hidden: %v", e)
	}
}

func TestPressurePayloadStaysWithinProductLimits(t *testing.T) {
	var p struct {
		Env map[string]string `json:"env_vars"`
	}
	b := pressurePayload("genesis-0000000000000000", pressureWrites)
	// Product limits: 200 environment entries and a 1 MiB request body.
	if json.Unmarshal(b, &p) != nil || len(p.Env) != pressureWrites+2 || len(p.Env) > 200 || len(b) > 1<<20 {
		t.Fatalf("entries=%d bytes=%d", len(p.Env), len(b))
	}
}

func TestCampaignSinkHoldsFullDayOfOnHostEvidence(t *testing.T) {
	emit := func(bytes int) error {
		s := &campaignSink{w: io.Discard, run: "genesis-0000000000000000", bytes: bytes}
		return s.emit(CampaignEvent{Type: "cleanup_started"})
	}
	// 271 MB is the v16 AMD64 transcript projected from 15 to 24 hours.
	if e := emit(271_000_000); e != nil {
		t.Fatalf("24h transcript refused: %v", e)
	}
	if e := emit(MaxCampaignEvidence); e == nil {
		t.Fatal("transcript is unbounded")
	}
}
