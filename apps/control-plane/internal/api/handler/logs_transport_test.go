package handler

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/mevlutkural/moduleos/apps/control-plane/internal/swarm"
)

// A real net/http chunk decoder distinguishes an unfinished HTTP message
// (underlying unexpected EOF) from a complete message containing a short
// Docker field (underlying plain EOF). No Docker daemon is contacted.
func interruptedHTTPLogBody(t *testing.T, data []byte, complete bool) io.ReadCloser {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprint(rw, "HTTP/1.1 200 OK\r\nContent-Type: application/octet-stream\r\nTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n")
		if len(data) > 0 {
			fmt.Fprintf(rw, "%x\r\n", len(data))
			rw.Write(data)
			fmt.Fprint(rw, "\r\n")
		}
		if complete {
			fmt.Fprint(rw, "0\r\n\r\n")
		}
		rw.Flush()
	}))
	t.Cleanup(s.Close)
	client := s.Client()
	client.Timeout = 2 * time.Second
	response, err := client.Get(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { response.Body.Close() })
	return response.Body
}

func TestLogStreamSeparatesRealHTTPInterruptionFromCompleteMalformedDockerFrames(t *testing.T) {
	frame := dockerFrame(1, "ready\n")
	badHeader := dockerFrame(1, "private-malformed-payload")
	badHeader[1] = 1
	for _, tc := range []struct {
		name       string
		data       []byte
		complete   bool
		code       string
		retry, log bool
	}{
		{"zero_byte_unexpected_eof", nil, false, "log_stream_unavailable", true, false},
		{"cut_header", frame[:3], false, "log_stream_unavailable", true, false},
		{"cut_payload", frame[:10], false, "log_stream_unavailable", true, false},
		{"cut_at_frame_boundary", frame, false, "log_stream_unavailable", true, true},
		{"complete_short_header", frame[:3], true, "invalid_log_stream", false, false},
		{"complete_short_payload", frame[:10], true, "invalid_log_stream", false, false},
		{"complete_bad_header", badHeader, true, "invalid_log_stream", false, false},
		{"clean_complete_frame", frame, true, "", false, true},
		{"clean_empty", nil, true, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &ownedLogReader{reader: interruptedHTTPLogBody(t, tc.data, tc.complete)}
			var output bytes.Buffer
			h := newTestLogsHandler(t, &logServiceStub{})
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			reason := h.writeStream(bufio.NewWriter(&output), ctx, reader, swarm.LogFramingMultiplexed, "request-id")
			if tc.code == "" {
				if reason != "eof" || strings.Contains(output.String(), "event: error") {
					t.Fatalf("clean completion misclassified: %q %q", reason, output.String())
				}
			} else {
				if reason != "upstream_error" {
					t.Fatal("wrong terminal reason", reason)
				}
				parts := strings.Split(output.String(), "event: error\ndata: ")
				if len(parts) != 2 {
					t.Fatalf("missing error event: %q", output.String())
				}
				var response LogStreamErrorResponse
				if err := json.Unmarshal([]byte(strings.Split(parts[1], "\n")[0]), &response); err != nil {
					t.Fatal(err)
				}
				if response.Code != tc.code || response.Retryable != tc.retry {
					t.Fatal("transport/framing distinction lost", response)
				}
			}
			if strings.Contains(output.String(), "event: log") != tc.log {
				t.Fatal("completed log frame lost or fabricated")
			}
			if strings.Contains(output.String(), "private-malformed-payload") || strings.Contains(output.String(), "unexpected EOF") {
				t.Fatal("private upstream data leaked")
			}
		})
	}
}

func TestTailKeeps502ForRealInterruptedOrMalformedSnapshot(t *testing.T) {
	frame := dockerFrame(1, "ready\n")
	for _, tc := range []struct {
		name     string
		data     []byte
		complete bool
	}{
		{"zero_byte_cut", nil, false}, {"header_cut", frame[:3], false}, {"payload_cut", frame[:10], false},
		{"frame_boundary_cut", frame, false}, {"complete_short_header", frame[:3], true}, {"complete_short_payload", frame[:10], true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestLogsHandler(t, &logServiceStub{stream: &swarm.LogStream{Reader: interruptedHTTPLogBody(t, tc.data, tc.complete), Framing: swarm.LogFramingMultiplexed}})
			app := fiber.New()
			app.Get("/apps/:name/logs", h.Tail)
			response, err := app.Test(httptest.NewRequest(http.MethodGet, "/apps/api/logs", nil), fiber.TestConfig{Timeout: 3 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			data, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != http.StatusBadGateway || !bytes.Contains(data, []byte(`"code":"invalid_log_stream"`)) {
				t.Fatalf("tail contract changed: %d %s", response.StatusCode, data)
			}
			if bytes.Contains(data, []byte("unexpected EOF")) {
				t.Fatal("upstream error leaked")
			}
		})
	}
}

type fieldAndErrorReader struct {
	data []byte
	err  error
}

func (r *fieldAndErrorReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, r.err
	}
	return n, nil
}

type noProgressLogReader struct{}

func (noProgressLogReader) Read([]byte) (int, error) { return 0, nil }

func TestLogDecoderDeliversFullFrameBeforeSimultaneousTransportError(t *testing.T) {
	payload := strings.Repeat("x", 70*1024) + "\n"
	frame := dockerFrame(1, payload)
	upstream := errors.New("private upstream transport failure")
	reader := io.MultiReader(bytes.NewReader(frame[:8]), &fieldAndErrorReader{data: frame[8:], err: upstream})
	d, err := newLogDecoder(reader, swarm.LogFramingMultiplexed, 128*1024, 0)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := d.Next()
	if err != nil || entry.Stream != "stdout" || entry.Message != strings.TrimSuffix(payload, "\n") {
		t.Fatal("complete frame was swallowed", err)
	}
	_, err = d.Next()
	if !errors.Is(err, upstream) || errors.Is(err, errMalformedLogData) || strings.Contains(err.Error(), "private") {
		t.Fatal("pending transport failure lost or leaked", err)
	}
}

func TestLogFieldBoundsZeroProgressReader(t *testing.T) {
	if _, err := readLogField(noProgressLogReader{}, make([]byte, 8)); !errors.Is(err, io.ErrNoProgress) {
		t.Fatal("empty reader not bounded", err)
	}
}
