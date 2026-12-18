package genesis

import (
	"bufio"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type liveStream struct {
	response *http.Response
	cancel   context.CancelFunc
	done     chan struct{}
	once     sync.Once
	closed   func() error
}

func (s *liveStream) close() bool {
	ok := true
	s.once.Do(func() {
		s.cancel()
		_ = s.response.Body.Close()
		if s.closed != nil && s.closed() != nil {
			ok = false
		}
	})
	select {
	case <-s.done:
		return ok
	case <-time.After(3 * time.Second):
		return false
	}
}

func (c *liveCases) openStream(ctx context.Context, a replayApp, consume bool) (*liveStream, int, error) {
	return c.openStreamDuring(ctx, ctx, a, consume)
}

// Admission is bounded separately from the successfully admitted stream's life.
// Cancelling a polling deadline must not silently close the slot just reused.
func (c *liveCases) openStreamDuring(ctx, admission context.Context, a replayApp, consume bool) (*liveStream, int, error) {
	id, err := freshNonce()
	if err != nil {
		return nil, 0, liveInvalid("collector")
	}
	observer := c.observeStream
	proof := func(stage string, code int, reason string) error {
		if observer == nil {
			return nil
		}
		p := SSEProof{Schema: semanticVersion, Stage: stage, Stream: id, App: a.ID, HTTP: code, Reason: reason}
		if stage == "end" {
			p.UTC = time.Now().UTC().Format(time.RFC3339Nano)
		}
		return observer(p)
	}
	streamCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	stopAdmission := context.AfterFunc(admission, cancel)
	defer stopAdmission()
	r, _ := http.NewRequestWithContext(streamCtx, "GET", c.o.APIBase+"/api/v1/apps/"+a.Name+"/logs/stream?tail=5", nil)
	r.Header.Set("Authorization", "Bearer "+c.o.APIKey.value)
	r.Header.Set("Accept-Encoding", "identity")
	client := &http.Client{Transport: c.http.transport, CheckRedirect: c.http.client.CheckRedirect}
	response, err := client.Do(r)
	if err != nil {
		cancel()
		return nil, 0, liveInvalid("collector")
	}
	if response.StatusCode != 200 {
		code := response.StatusCode
		_ = response.Body.Close()
		cancel()
		if code == 429 && proof("rejected", code, "limit") != nil {
			return nil, code, liveInvalid("collector")
		}
		return nil, code, nil
	}
	media, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if media != "text/event-stream" {
		response.Body.Close()
		cancel()
		return nil, 200, liveFail("sse_limit")
	}
	s := &liveStream{response: response, cancel: cancel, done: make(chan struct{})}
	s.closed = func() error { return proof("closed", 0, "cancelled") }
	if !consume {
		if proof("admitted", 200, "slow") != nil {
			s.cancel()
			s.response.Body.Close()
			return nil, 200, liveInvalid("collector")
		}
		close(s.done)
		return s, 200, nil
	}
	first := make(chan bool, 1)
	go func() {
		seen := false
		reason := "eof"
		defer func() {
			if streamCtx.Err() != nil {
				reason = "cancelled"
			}
			_ = proof("end", 0, reason)
			if !seen {
				select {
				case first <- false:
				default:
				}
			}
			close(s.done)
		}()
		scanner := bufio.NewScanner(&labBody{ReadCloser: response.Body, remaining: 64 << 20})
		scanner.Buffer(make([]byte, 4096), 8192)
		event, matched := "", false
		for scanner.Scan() {
			line := scanner.Text()
			if line == "event: log" {
				event = "log"
			}
			if line == "event: error" {
				reason = "malformed"
				return
			}
			if strings.HasPrefix(line, "data:") && event == "log" {
				var payload struct {
					Stream  string `json:"stream"`
					Message string `json:"message"`
				}
				if strict([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &payload) != nil {
					reason = "malformed"
					return
				}
				matched = strings.Contains(payload.Message, "ops-"+c.o.Guard.RunID+"-a")
			}
			if line == "" {
				// Only the blank line delivers the event to an SSE client.
				if matched && !seen {
					seen = true
					first <- true
				}
				event, matched = "", false
			}
		}
		if scanner.Err() != nil {
			reason = sseReadEnd(scanner.Err(), response)
		}
		if !seen {
			select {
			case first <- false:
			default:
			}
		}
	}()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case ok := <-first:
		if ok {
			if proof("admitted", 200, "frame") != nil {
				s.close()
				return nil, 200, liveInvalid("collector")
			}
			return s, 200, nil
		}
	case <-admission.Done():
	case <-timer.C:
	}
	s.close()
	return nil, 200, liveInvalid("collector")
}

func sseReadEnd(err error, r *http.Response) string {
	if err == nil {
		return "eof"
	}
	if r != nil && errors.Is(err, io.ErrUnexpectedEOF) && len(r.TransferEncoding) == 1 && r.TransferEncoding[0] == "chunked" && r.ContentLength == -1 {
		return "remote_truncated"
	}
	return "read_error"
}

func liveHeldActive(held []*liveStream) bool {
	for _, s := range held {
		select {
		case <-s.done:
			return false
		default:
		}
	}
	return true
}
func (c *liveCases) reuse(ctx context.Context, a replayApp) (*liveStream, error) {
	return c.reuseStream(ctx, a, true)
}
func (c *liveCases) reuseStream(ctx context.Context, a replayApp, consume bool) (*liveStream, error) {
	var stream *liveStream
	err := c.wait(ctx, 30*time.Second, func(admission context.Context) (bool, error) {
		var code int
		var err error
		stream, code, err = c.openStreamDuring(ctx, admission, a, consume)
		if err != nil {
			return false, err
		}
		if code == 429 {
			return false, nil
		}
		if code != 200 {
			return false, liveFail("sse_slot")
		}
		return true, nil
	})
	return stream, err
}

func (c *liveCases) sse(ctx context.Context) error {
	g := c.o.Guard
	count := (g.SSEGlobal+g.SSEPerApp-1)/g.SSEPerApp + 1
	apps := make([]replayApp, 0, count)
	for n := 0; n < count; n++ {
		a, _, err := c.create(ctx, g.RunID+"-sse"+strconv.Itoa(n), g.FixtureA, false)
		if err != nil {
			return err
		}
		if _, _, err = c.converged(ctx, a, g.FixtureA); err != nil {
			return err
		}
		apps = append(apps, a)
	}
	held := []*liveStream{}
	defer func() {
		for _, stream := range held {
			stream.close()
		}
	}()
	for n := 0; n < g.SSEPerApp; n++ {
		stream, code, err := c.openStream(ctx, apps[0], true)
		if err != nil {
			return err
		}
		if code != 200 {
			return liveFail("sse_limit")
		}
		held = append(held, stream)
	}
	if !liveHeldActive(held) {
		return liveFail("sse_slot")
	}
	stream, code, err := c.openStream(ctx, apps[0], true)
	if stream != nil {
		stream.close()
	}
	if err != nil {
		return err
	}
	if code != 429 {
		return liveFail("sse_limit")
	}
	if err = c.event("sse_app_limit", Pass, "ok", 429, apps[0], "", nil); err != nil {
		return err
	}
	for _, stream := range held {
		if !stream.close() {
			return liveInvalid("collector")
		}
	}
	held = nil
	reused, err := c.reuse(ctx, apps[0])
	if err != nil {
		return err
	}
	if !reused.close() {
		return liveInvalid("collector")
	}
	for n := 0; n < g.SSEGlobal; n++ {
		a := apps[n/g.SSEPerApp]
		stream, err := c.reuse(ctx, a)
		if err != nil {
			return err
		}
		held = append(held, stream)
	}
	spare := apps[len(apps)-1]
	if !liveHeldActive(held) {
		return liveFail("sse_slot")
	}
	stream, code, err = c.openStream(ctx, spare, true)
	if stream != nil {
		stream.close()
	}
	if err != nil {
		return err
	}
	if code != 429 {
		return liveFail("sse_limit")
	}
	if err = c.event("sse_global_limit", Pass, "ok", 429, spare, "", nil); err != nil {
		return err
	}
	if !held[0].close() {
		return liveInvalid("collector")
	}
	held = held[1:]
	reused, err = c.reuse(ctx, spare)
	if err != nil {
		return err
	}
	if !reused.close() {
		return liveInvalid("collector")
	}
	for _, stream := range held {
		if !stream.close() {
			return liveInvalid("collector")
		}
	}
	held = nil
	// Fill the application limit with one deliberately non-draining client.
	for n := 0; n < g.SSEPerApp-1; n++ {
		stream, err := c.reuse(ctx, apps[0])
		if err != nil {
			return err
		}
		held = append(held, stream)
	}
	slow, err := c.reuseStream(ctx, apps[0], false)
	if err != nil {
		return err
	}
	defer slow.close()
	if !liveHeldActive(held) {
		return liveFail("sse_slot")
	}
	probe, code, err := c.openStream(ctx, apps[0], true)
	if probe != nil {
		probe.close()
	}
	if err != nil {
		return err
	}
	if code != 429 {
		return liveFail("sse_limit")
	}
	// Closing its actual connection, without relying only on local slot counts.
	if !slow.close() {
		return liveInvalid("collector")
	}
	reused, err = c.reuse(ctx, apps[0])
	if err != nil {
		return err
	}
	if !reused.close() {
		return liveInvalid("collector")
	}
	for _, stream := range held {
		if !stream.close() {
			return liveInvalid("collector")
		}
	}
	held = nil
	if err = c.event("sse_reuse", Pass, "ok", 200, apps[0], "", nil); err != nil {
		return err
	}
	for _, a := range apps {
		if err = c.delete(ctx, a); err != nil {
			return err
		}
	}
	c.checks = append(c.checks, "sse_limits_cancellation_reuse")
	return nil
}
