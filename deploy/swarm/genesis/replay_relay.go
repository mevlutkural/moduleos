package genesis

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

type relayWitness struct {
	ack     acceptance
	receipt ReplayReceipt
	err     error
}

func dropAcceptedResponse(ctx context.Context, api *replayAPI, path string, payload []byte, etag, key, name string) (acceptance, ReplayReceipt, bool, int, error) {
	return dropAcceptedResponseObserved(ctx, api, path, payload, etag, key, name, nil)
}
func dropAcceptedResponseObserved(ctx context.Context, api *replayAPI, path string, payload []byte, etag, key, name string, observe func(Kind, ReplayReceipt) error) (acceptance, ReplayReceipt, bool, int, error) {
	witness := make(chan relayWitness, 1)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return acceptance{}, ReplayReceipt{Check: UpstreamAccepted, Verdict: Invalid}, false, 0, replayError("relay_setup")
	}
	relayCtx, cancel := context.WithCancel(ctx)
	var used atomic.Bool
	server := &http.Server{ReadHeaderTimeout: api.timeout, ReadTimeout: api.timeout, WriteTimeout: api.timeout, IdleTimeout: api.timeout, MaxHeaderBytes: 8 << 10, ErrorLog: log.New(io.Discard, "", 0)}
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !used.CompareAndSwap(false, true) {
			w.WriteHeader(409)
			return
		}
		result := relayWitness{receipt: ReplayReceipt{Check: UpstreamAccepted, Verdict: Invalid}, err: replayError("relay_request")}
		defer func() {
			witness <- result
			if h, ok := w.(http.Hijacker); ok {
				connection, _, err := h.Hijack()
				if err == nil {
					_ = connection.Close()
				}
			}
		}()
		if r.Method != "POST" || r.URL.Path != path || r.URL.RawQuery != "" || r.ContentLength != int64(len(payload)) ||
			len(r.Header.Values("Authorization")) != 1 || r.Header.Get("Authorization") != "Bearer "+api.key || r.Header.Get("If-Match") != etag || r.Header.Get("Idempotency-Key") != key {
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 4097))
		if err != nil || len(body) > 4096 || !bytes.Equal(body, payload) {
			return
		}
		response, err := api.call(relayCtx, "POST", path, payload, etag, key, true)
		result.receipt.UpstreamHTTP = response.code
		if err != nil || response.code != 202 || strict(response.body, &result.ack) != nil || !uuidText.MatchString(result.ack.ID) || result.ack.Application != name || result.ack.Generation != 2 || result.ack.Status != "accepted" ||
			len(response.header.Values("ETag")) != 1 || response.header.Get("ETag") != strings.TrimSuffix(etag, `:1"`)+`:2"` ||
			len(response.header.Values("Location")) != 1 || response.header.Get("Location") != strings.TrimSuffix(path, "/deploy")+"/deployments/"+result.ack.ID {
			return
		}
		result.receipt.Verdict = Pass
		result.err = nil
		if observe != nil && observe(Injection, result.receipt) != nil {
			result.receipt.Verdict = Invalid
			result.err = replayError("evidence_failed")
		}
	})
	done := make(chan struct{})
	go func() { defer close(done); _ = server.Serve(listener) }()
	defer func() {
		cancel()
		shutdown, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		if server.Shutdown(shutdown) != nil {
			_ = server.Close()
		}
		_ = listener.Close()
		<-done
	}()
	eof, n, clientErr := requestActualLoss(ctx, listener.Addr().String(), path, payload, etag, key, api.key, 2*api.timeout)
	select {
	case receipt := <-witness:
		if receipt.err != nil {
			return receipt.ack, receipt.receipt, eof, n, receipt.err
		}
		if clientErr != nil {
			return receipt.ack, receipt.receipt, eof, n, clientErr
		}
		return receipt.ack, receipt.receipt, eof, n, nil
	case <-ctx.Done():
		return acceptance{}, ReplayReceipt{Check: UpstreamAccepted, Verdict: Invalid}, eof, n, replayError("relay_deadline")
	}
}

// A completed upstream 202 is not enough: the initiating client must receive
// zero bytes followed by EOF, not merely any transport error or timeout.
func requestActualLoss(ctx context.Context, address, path string, payload []byte, etag, key, credential string, timeout time.Duration) (bool, int, error) {
	connection, err := (&net.Dialer{Timeout: timeout}).DialContext(ctx, "tcp", address)
	if err != nil {
		return false, 0, replayError("client_transport")
	}
	defer connection.Close()
	stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
	defer stop()
	deadline := time.Now().Add(timeout)
	if parent, ok := ctx.Deadline(); ok && parent.Before(deadline) {
		deadline = parent
	}
	_ = connection.SetDeadline(deadline)
	request, err := http.NewRequest("POST", "http://"+address+path, bytes.NewReader(payload))
	if err != nil {
		return false, 0, replayError("client_request")
	}
	request.Header.Set("Authorization", "Bearer "+credential)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("If-Match", etag)
	request.Header.Set("Idempotency-Key", key)
	if request.Write(connection) != nil {
		return false, 0, replayError("client_write")
	}
	var one [1]byte
	n, err := connection.Read(one[:])
	if n == 0 && errors.Is(err, io.EOF) {
		return true, 0, nil
	}
	return false, n, replayError("client_loss_not_proven")
}
