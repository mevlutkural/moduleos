package genesis

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"sync"
	"time"
)

func (a *LabAgent) serveFault(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	h, ok := a.backend.(*labHost)
	if !ok || h.native == nil || r.Method != "POST" || r.URL.RawQuery != "" || media != "application/json" || len(r.Header.Values("Authorization")) != 1 || !hmac.Equal([]byte(r.Header.Get("Authorization")), []byte("Bearer "+a.key.value)) {
		w.WriteHeader(401)
		io.WriteString(w, `{"error":"fault_request_refused"}`)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	defer r.Body.Close()
	b, e := io.ReadAll(r.Body)
	var req NativeRequest
	if e != nil || decodeLab(b, &req) != nil || !req.valid(a.guard.RunID) {
		w.WriteHeader(400)
		io.WriteString(w, `{"error":"fault_request_refused"}`)
		return
	}
	ctx, stop := context.WithTimeout(r.Context(), 150*time.Second)
	defer stop()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(155 * time.Second))
	if lockReadState(ctx, &a.mu) != nil {
		return
	}
	defer a.mu.Unlock()
	receipt := h.native.execute(ctx, req)
	_ = json.NewEncoder(w).Encode(receipt)
}

type nativeClient struct {
	mu        sync.Mutex
	base      string
	guard     LabGuard
	key       Credential
	client    *http.Client
	transport *http.Transport
	ambiguous bool
}

func newNativeClient(base string, g LabGuard, key Credential) (*nativeClient, error) {
	base, e := ObserverBase(base)
	if e != nil || g.Faults == nil || !g.validate() || len(key.value) < 32 {
		return nil, errors.New("native_client_invalid")
	}
	c, t := loopbackClient(base, 160*time.Second)
	return &nativeClient{base: base, guard: g, key: key, client: c, transport: t}, nil
}
func (c *nativeClient) close() { c.transport.CloseIdleConnections() }
func freshNonce() (string, error) {
	var n [16]byte
	_, e := rand.Read(n[:])
	return hex.EncodeToString(n[:]), e
}
func (c *nativeClient) call(parent context.Context, op NativeOperation, id ScenarioID, lease string, arm *WitnessArm) (NativeReceipt, error) {
	return c.callObserved(parent, op, id, lease, arm, nil)
}
func (c *nativeClient) callObserved(parent context.Context, op NativeOperation, id ScenarioID, lease string, arm *WitnessArm, dispatch func(NativeRequest) error) (NativeReceipt, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	effect := op == NativeConfigure || op == NativeInject || op == NativePrepare || op == NativeCommit
	if c.ambiguous && effect {
		return NativeReceipt{}, errors.New("native_effect_uncertain")
	}
	nonce, e := freshNonce()
	if e != nil {
		return NativeReceipt{}, e
	}
	req := NativeRequest{Schema: NativeVersion, Run: c.guard.RunID, Operation: op, Scenario: id, Nonce: nonce, Lease: lease, Arm: arm}
	if !req.valid(c.guard.RunID) {
		return NativeReceipt{}, errors.New("native_request_invalid")
	}
	b, _ := json.Marshal(req)
	budget := 155 * time.Second
	if op == NativeObserve || op == NativePreflight {
		budget = 20 * time.Second
	}
	ctx, stop := context.WithTimeout(parent, budget)
	defer stop()
	r, _ := http.NewRequestWithContext(ctx, "POST", c.base+"/v1/fault", bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer "+c.key.value)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept-Encoding", "identity")
	if err := readSlotError(ctx); err != nil {
		return NativeReceipt{}, err
	}
	if dispatch != nil {
		if err := dispatch(req); err != nil {
			return NativeReceipt{}, err
		}
	}
	if err := readSlotError(ctx); err != nil {
		return NativeReceipt{}, err
	}
	x, e := c.client.Do(r)
	if e != nil {
		captureObservation(ctx)
		if effect {
			c.ambiguous = true
		}
		return NativeReceipt{}, errors.New("native_transport")
	}
	defer x.Body.Close()
	data, e := io.ReadAll(io.LimitReader(x.Body, 16385))
	captureObservation(ctx)
	var receipt NativeReceipt
	if e != nil || len(data) > 16384 || x.StatusCode != 200 || decodeLab(data, &receipt) != nil || !receipt.verify(c.guard.Faults.AgentPublic) || receipt.Run != c.guard.RunID || receipt.Scope != nativeScope(c.guard) || receipt.Operation != op || receipt.Scenario != id || receipt.Nonce != nonce || (lease != "" && receipt.Lease != lease) {
		if effect {
			c.ambiguous = true
		}
		return NativeReceipt{}, errors.New("native_receipt_invalid")
	}
	if receipt.Reason != "ok" {
		return receipt, errors.New("native_observation_invalid")
	}
	return receipt, nil
}
