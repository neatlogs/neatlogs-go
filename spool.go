package neatlogs

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

const (
	// defaultSpoolMaxBytes is the disk budget for spooled spans. It is the one
	// remaining limit: past it spans are dropped and counted in
	// span_spool_drops, because no disk is unbounded.
	defaultSpoolMaxBytes int64 = 1 << 30
	spoolSegmentBytes    int64 = 8 << 20
	spoolFrameHeader           = 8
	spoolSegmentPrefix         = "seg-"
	spoolSegmentSuffix         = ".spool"
	// spoolMaxRecordBytes rejects a corrupt length prefix before allocating.
	spoolMaxRecordBytes = 512 << 20
)

var (
	errSpoolFull   = errors.New("neatlogs: span spool is full")
	errSpoolClosed = errors.New("neatlogs: span spool is closed")
)

// spanSpool is a bounded on-disk FIFO of ended spans. When the in-memory
// delivery queue is over its byte budget, spans are written here instead of
// being dropped, then replayed in order once the exporter catches up.
//
// Each record is one OTLP/protobuf envelope (the same wire form that is
// exported) with a length and CRC32 frame. Files are created 0600 in a 0700
// directory. A span on disk survives a stalled exporter and, when the
// directory is explicitly configured, a process restart or crash.
type spanSpool struct {
	dir      string
	owned    bool
	maxBytes int64

	mu        sync.Mutex
	closed    bool
	seq       int
	writer    *os.File
	writerLen int64
	sealed    []string
	sizes     map[string]int64
	counts    map[string]int64
	diskBytes int64
	pending   int64

	reader     *os.File
	readerBuf  *bufio.Reader
	readerPath string
}

// newSpanSpool opens dir, adopting any segments already there. owned marks a
// directory this process created for itself, which is removed once empty.
func newSpanSpool(dir string, owned bool, maxBytes int64) (*spanSpool, error) {
	if maxBytes <= 0 {
		maxBytes = defaultSpoolMaxBytes
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &spanSpool{dir: dir, owned: owned, maxBytes: maxBytes, sizes: make(map[string]int64), counts: make(map[string]int64)}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, spoolSegmentPrefix) || !strings.HasSuffix(name, spoolSegmentSuffix) {
			continue
		}
		path := filepath.Join(dir, name)
		count, size, err := scanSpoolSegment(path)
		if err != nil {
			return nil, err
		}
		s.sealed = append(s.sealed, path)
		s.sizes[path] = size
		s.counts[path] = count
		s.diskBytes += size
		s.pending += count
	}
	sort.Strings(s.sealed)
	for _, path := range s.sealed {
		var n int
		if _, err := fmt.Sscanf(filepath.Base(path), spoolSegmentPrefix+"%d"+spoolSegmentSuffix, &n); err == nil && n >= s.seq {
			s.seq = n + 1
		}
	}
	return s, nil
}

// scanSpoolSegment counts the intact records in a segment without decoding them.
func scanSpoolSegment(path string) (count, size int64, err error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return 0, 0, err
	}
	reader := bufio.NewReader(file)
	header := make([]byte, spoolFrameHeader)
	for {
		if _, err := io.ReadFull(reader, header); err != nil {
			return count, info.Size(), nil
		}
		length := int64(binary.BigEndian.Uint32(header[:4]))
		if length > spoolMaxRecordBytes {
			return count, info.Size(), nil
		}
		if _, err := reader.Discard(int(length)); err != nil {
			return count, info.Size(), nil
		}
		count++
	}
}

func (s *spanSpool) empty() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending == 0
}

func (s *spanSpool) pendingCount() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending < 0 {
		return 0
	}
	return uint64(s.pending)
}

// write appends one span. It returns errSpoolFull at the disk budget and any
// filesystem error otherwise; the caller counts the span as lost in both cases.
func (s *spanSpool) write(span sdktrace.ReadOnlySpan) error {
	payload, err := encodeSpanEnvelope(span)
	if err != nil {
		return err
	}
	return s.writeRecord(payload)
}

func (s *spanSpool) writeRecord(payload []byte) error {
	frame := make([]byte, spoolFrameHeader+len(payload))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(payload)))
	binary.BigEndian.PutUint32(frame[4:8], crc32.ChecksumIEEE(payload))
	copy(frame[spoolFrameHeader:], payload)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errSpoolClosed
	}
	if s.diskBytes+int64(len(frame)) > s.maxBytes {
		return errSpoolFull
	}
	if s.writer == nil {
		path := filepath.Join(s.dir, fmt.Sprintf("%s%09d%s", spoolSegmentPrefix, s.seq, spoolSegmentSuffix))
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		s.seq++
		s.writer, s.writerLen = file, 0
		s.sizes[path] = 0
		s.counts[path] = 0
	}
	path := s.writer.Name()
	n, err := s.writer.Write(frame)
	s.writerLen += int64(n)
	s.sizes[path] = s.writerLen
	s.diskBytes += int64(n)
	if err != nil {
		// A partial frame would corrupt the tail. Seal the segment so later
		// records start a fresh file; the reader stops at the bad frame.
		s.sealWriterLocked()
		return err
	}
	s.pending++
	s.counts[path]++
	if s.writerLen >= spoolSegmentBytes {
		s.sealWriterLocked()
	}
	return nil
}

func (s *spanSpool) sealWriterLocked() {
	if s.writer == nil {
		return
	}
	path := s.writer.Name()
	_ = s.writer.Close()
	s.writer = nil
	s.sealed = append(s.sealed, path)
}

// next returns the oldest span, or ok=false when the spool is empty. A corrupt
// record ends its segment: the rest of that file cannot be framed, so it is
// discarded and reported through corrupt.
func (s *spanSpool) next() (span sdktrace.ReadOnlySpan, corrupt int64, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		if s.reader == nil {
			if len(s.sealed) == 0 {
				if s.writer == nil || s.writerLen == 0 {
					return nil, corrupt, false
				}
				s.sealWriterLocked()
			}
			path := s.sealed[0]
			file, err := os.Open(path)
			if err != nil {
				s.dropSegmentLocked(path, &corrupt)
				s.sealed = s.sealed[1:]
				continue
			}
			s.reader, s.readerBuf, s.readerPath = file, bufio.NewReader(file), path
			s.sealed = s.sealed[1:]
		}
		header := make([]byte, spoolFrameHeader)
		if _, err := io.ReadFull(s.readerBuf, header); err != nil {
			s.finishReaderLocked()
			continue
		}
		length := int64(binary.BigEndian.Uint32(header[:4]))
		if length > spoolMaxRecordBytes {
			s.abandonReaderLocked(&corrupt)
			continue
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(s.readerBuf, payload); err != nil || crc32.ChecksumIEEE(payload) != binary.BigEndian.Uint32(header[4:8]) {
			s.abandonReaderLocked(&corrupt)
			continue
		}
		s.pending--
		s.counts[s.readerPath]--
		decoded, err := decodeSpanEnvelope(payload)
		if err != nil {
			corrupt++
			continue
		}
		return decoded, corrupt, true
	}
}

func (s *spanSpool) finishReaderLocked() {
	if s.reader == nil {
		return
	}
	_ = s.reader.Close()
	_ = os.Remove(s.readerPath)
	s.diskBytes -= s.sizes[s.readerPath]
	delete(s.sizes, s.readerPath)
	delete(s.counts, s.readerPath)
	s.reader, s.readerBuf, s.readerPath = nil, nil, ""
}

// abandonReaderLocked discards an unreadable segment tail and counts the
// records still believed to be in it as corrupt.
func (s *spanSpool) abandonReaderLocked(corrupt *int64) {
	lost := s.counts[s.readerPath]
	s.pending -= lost
	*corrupt += lost
	s.finishReaderLocked()
}

func (s *spanSpool) dropSegmentLocked(path string, corrupt *int64) {
	_ = os.Remove(path)
	s.pending -= s.counts[path]
	*corrupt += s.counts[path]
	s.diskBytes -= s.sizes[path]
	delete(s.sizes, path)
	delete(s.counts, path)
}

// close releases file handles. Spans still on disk stay there for the next
// process when the directory was configured; an owned temp directory is removed
// only when nothing is left in it.
func (s *spanSpool) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	if s.writer != nil {
		_ = s.writer.Close()
		s.writer = nil
	}
	if s.reader != nil {
		_ = s.reader.Close()
		s.reader = nil
	}
	if s.owned && s.pending <= 0 {
		_ = os.RemoveAll(s.dir)
	}
}
