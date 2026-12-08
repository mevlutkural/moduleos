package handler

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"sort"

	"github.com/mevlutkural/moduleos/apps/control-plane/internal/swarm"
)

var (
	errInvalidLogFraming  = errors.New("invalid runtime log framing")
	errLogPayloadLimit    = errors.New("runtime log payload exceeds limit")
	errMalformedLogData   = errors.New("runtime log data is malformed")
	errRuntimeLogUpstream = errors.New("runtime log upstream reported an error")
)

type pendingLogLine struct {
	data    []byte
	lastSeq uint64
}

// Streaming transport loss is retryable. Snapshots retain their historical
// rejection of an incomplete response; the tail caller maps this typed marker
// back to its existing malformed-snapshot contract without leaking the cause.
type logTransportInterruption struct{ cause error }

func (*logTransportInterruption) Error() string   { return "runtime log transport interrupted" }
func (e *logTransportInterruption) Unwrap() error { return e.cause }
func logReadInterruption(count int, err error) error {
	if count > 0 || errors.Is(err, io.ErrUnexpectedEOF) {
		return &logTransportInterruption{cause: err}
	}
	return err
}

type logDecoder struct {
	reader         *bufio.Reader
	maxEntryBytes  int64
	maxTotalBytes  int64
	totalBytes     int64
	sequence       uint64
	pending        map[string]*pendingLogLine
	queue          []LogEntryResponse
	bufferedStream string
	bufferedChunk  []byte
	eof            bool
	pendingErr     error
}

func newLogDecoder(reader io.Reader, framing swarm.LogFraming, maxEntryBytes, maxTotalBytes int64) (*logDecoder, error) {
	if reader == nil || maxEntryBytes < 1 || maxTotalBytes < 0 {
		return nil, errInvalidLogFraming
	}
	if framing != swarm.LogFramingMultiplexed {
		return nil, errInvalidLogFraming
	}
	bufferSize := int(min(maxEntryBytes+1, 64*1024))
	return &logDecoder{
		reader:        bufio.NewReaderSize(reader, bufferSize),
		maxEntryBytes: maxEntryBytes, maxTotalBytes: maxTotalBytes,
		pending: make(map[string]*pendingLogLine),
	}, nil
}

func (d *logDecoder) Next() (LogEntryResponse, error) {
	for {
		if len(d.queue) > 0 {
			entry := d.queue[0]
			d.queue = d.queue[1:]
			return entry, nil
		}
		if len(d.bufferedChunk) > 0 {
			chunk := d.bufferedChunk
			stream := d.bufferedStream
			d.bufferedChunk = nil
			d.bufferedStream = ""
			if err := d.consume(stream, chunk); err != nil {
				return LogEntryResponse{}, err
			}
			continue
		}
		if d.eof {
			return LogEntryResponse{}, io.EOF
		}
		if d.pendingErr != nil {
			err := d.pendingErr
			d.pendingErr = nil
			return LogEntryResponse{}, err
		}
		err := d.readMultiplexed()
		if errors.Is(err, io.EOF) {
			d.flushPending()
			d.eof = true
			continue
		}
		if err != nil {
			return LogEntryResponse{}, err
		}
	}
}

func (d *logDecoder) readMultiplexed() error {
	header := make([]byte, 8)
	count, err := readLogField(d.reader, header)
	if errors.Is(err, io.EOF) && count == 0 {
		return io.EOF
	}
	if err != nil && count < len(header) {
		if errors.Is(err, io.EOF) {
			return errMalformedLogData
		}
		return logReadInterruption(count, err)
	}
	if (header[0] < 1 || header[0] > 3) || header[1] != 0 || header[2] != 0 || header[3] != 0 {
		return errMalformedLogData
	}
	size := int64(binary.BigEndian.Uint32(header[4:]))
	if size == 0 {
		if header[0] == 3 {
			return errRuntimeLogUpstream
		}
		return errMalformedLogData
	}
	if size > d.maxEntryBytes {
		return errLogPayloadLimit
	}
	if err != nil {
		return logReadInterruption(count, err)
	}
	if err := d.noteBytes(size); err != nil {
		return err
	}
	payload := make([]byte, size)
	count, err = readLogField(d.reader, payload)
	if err != nil && count < len(payload) {
		if errors.Is(err, io.EOF) {
			return errMalformedLogData
		}
		return logReadInterruption(count, err)
	}
	if err != nil {
		d.pendingErr = logReadInterruption(count, err)
	}
	if header[0] == 3 {
		return errRuntimeLogUpstream
	}
	stream := "stdout"
	if header[0] == 2 {
		stream = "stderr"
	}
	return d.consume(stream, payload)
}

// Unlike io.ReadFull, preserve the underlying EOF exactly. A completed HTTP
// body ending inside a Docker field is malformed framing; an HTTP transport
// that itself reports unexpected EOF/reset is an upstream interruption. Do not
// turn the latter into a nonretryable log-contract error. Fields and no-progress
// reads remain bounded; a clean boundary EOF is handled only by the header.
func readLogField(reader io.Reader, field []byte) (int, error) {
	total, empty := 0, 0
	for total < len(field) {
		n, err := reader.Read(field[total:])
		total += n
		if total == len(field) {
			if err != nil && !errors.Is(err, io.EOF) {
				return total, err
			}
			return total, nil
		}
		if err != nil {
			return total, err
		}
		if n == 0 {
			empty++
			if empty >= 100 {
				return total, io.ErrNoProgress
			}
		} else {
			empty = 0
		}
	}
	return total, nil
}

func (d *logDecoder) noteBytes(size int64) error {
	if size < 0 || (d.maxTotalBytes > 0 && (size > d.maxTotalBytes || d.totalBytes > d.maxTotalBytes-size)) {
		return errLogPayloadLimit
	}
	d.totalBytes += size
	return nil
}

func (d *logDecoder) consume(stream string, chunk []byte) error {
	pending := d.pending[stream]
	if pending == nil {
		pending = &pendingLogLine{}
		d.pending[stream] = pending
	}
	for {
		newline := -1
		for index, value := range chunk {
			if value == '\n' {
				newline = index
				break
			}
		}
		segment := chunk
		if newline >= 0 {
			segment = chunk[:newline]
		}
		if int64(len(pending.data))+int64(len(segment)) > d.maxEntryBytes {
			return errLogPayloadLimit
		}
		pending.data = append(pending.data, segment...)
		d.sequence++
		pending.lastSeq = d.sequence
		if newline < 0 {
			return nil
		}
		message := pending.data
		if len(message) > 0 && message[len(message)-1] == '\r' {
			message = message[:len(message)-1]
		}
		d.queue = append(d.queue, LogEntryResponse{Stream: stream, Message: string(message)})
		pending.data = nil
		chunk = chunk[newline+1:]
		if len(chunk) > 0 {
			d.bufferedStream = stream
			d.bufferedChunk = chunk
		}
		return nil
	}
}

func (d *logDecoder) flushPending() {
	type pendingEntry struct {
		stream string
		line   *pendingLogLine
	}
	entries := make([]pendingEntry, 0, len(d.pending))
	for stream, line := range d.pending {
		if len(line.data) > 0 {
			entries = append(entries, pendingEntry{stream: stream, line: line})
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].line.lastSeq < entries[j].line.lastSeq })
	for _, entry := range entries {
		d.queue = append(d.queue, LogEntryResponse{Stream: entry.stream, Message: string(entry.line.data)})
	}
	clear(d.pending)
}
