// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package results

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-kusto-go/azkustoingest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockIngestor struct {
	mu           sync.Mutex
	payloads     []string
	options      [][]string
	err          error
	closeErr     error
	onFromReader func(call int) error
	calls        int
	closeCalls   int
	closed       bool
}

func (m *mockIngestor) FromReader(_ context.Context, reader io.Reader, opts ...azkustoingest.FileOption) (*azkustoingest.Result, error) {
	body, readErr := io.ReadAll(reader)
	var optStrs []string
	for _, o := range opts {
		optStrs = append(optStrs, o.String())
	}
	m.mu.Lock()
	m.calls++
	call := m.calls
	if readErr != nil {
		m.payloads = append(m.payloads, fmt.Sprintf("READ_ERROR: %v", readErr))
	} else {
		m.payloads = append(m.payloads, string(body))
	}
	m.options = append(m.options, optStrs)
	hook := m.onFromReader
	err := m.err
	m.mu.Unlock()
	if hook != nil {
		if hookErr := hook(call); hookErr != nil {
			return nil, hookErr
		}
	}
	return nil, err
}

func (m *mockIngestor) Close() error {
	m.mu.Lock()
	m.closeCalls++
	m.closed = true
	err := m.closeErr
	m.mu.Unlock()
	return err
}

func sampleOutcome(name string, runID int64) Outcome {
	return Outcome{
		RunID:       runID,
		RunAttempt:  1,
		TestName:    name,
		Suite:       "kueue",
		Status:      StatusPass,
		DurationSec: 1.23,
		Timestamp:   time.Date(2026, 4, 29, 12, 0, 0, 0, time.UTC),
		Branch:      "main",
	}
}

func TestKustoSink_FlushIngestsViaManaged(t *testing.T) {
	mock := &mockIngestor{}
	sink := newKustoSinkForTest(mock)

	ctx := context.Background()
	require.NoError(t, sink.Record(ctx, sampleOutcome("TestA", 100)))
	require.NoError(t, sink.Record(ctx, sampleOutcome("TestB", 100)))
	require.NoError(t, sink.Record(ctx, sampleOutcome("TestC", 100)))

	require.NoError(t, sink.Flush())

	require.Len(t, mock.payloads, 1, "expected exactly 1 FromReader call")

	payload := mock.payloads[0]
	assert.Contains(t, payload, "TestA")
	assert.Contains(t, payload, "TestB")
	assert.Contains(t, payload, "TestC")

	lines := strings.Split(strings.TrimSpace(payload), "\n")
	assert.Len(t, lines, 3, "expected 3 NDJSON lines in payload")

	require.Len(t, mock.options, 1, "expected options from 1 FromReader call")
	opts := mock.options[0]
	assert.Contains(t, opts, "FileFormat", "should pass FileFormat option")
	assert.Contains(t, opts, "IngestionMappingRef", "should pass IngestionMappingRef option")

	assert.True(t, mock.closed, "ingestor should be closed after Flush")
}

func TestKustoSink_FlushEmptyBuffer(t *testing.T) {
	mock := &mockIngestor{}
	sink := newKustoSinkForTest(mock)

	require.NoError(t, sink.Flush())

	assert.Empty(t, mock.payloads, "no FromReader call for empty buffer")
	assert.True(t, mock.closed, "ingestor should still be closed")
}

func TestKustoSink_FlushReturnsErrorAndRetainsBatchForRetry(t *testing.T) {
	ingestionErr := errors.New("ingestion timeout")
	mock := &mockIngestor{err: ingestionErr}
	sink := newKustoSinkForTest(mock)

	ctx := context.Background()
	require.NoError(t, sink.Record(ctx, sampleOutcome("TestFail1", 100)))
	require.NoError(t, sink.Record(ctx, sampleOutcome("TestFail2", 100)))

	err := sink.Flush()
	require.Error(t, err)
	assert.ErrorIs(t, err, ingestionErr)
	assert.Contains(t, err.Error(), "retained for retry")
	assert.NotContains(t, err.Error(), "outcomes lost")
	assert.False(t, mock.closed, "ingestor must stay open so Flush can be retried")
	assert.Equal(t, 0, mock.closeCalls)

	mock.mu.Lock()
	mock.err = nil
	mock.mu.Unlock()

	require.NoError(t, sink.Flush())
	require.Len(t, mock.payloads, 2)
	lines := strings.Split(strings.TrimSpace(mock.payloads[1]), "\n")
	require.Len(t, lines, 2)
	assert.Contains(t, lines[0], "TestFail1")
	assert.Contains(t, lines[1], "TestFail2")
	assert.True(t, mock.closed)
	assert.Equal(t, 1, mock.closeCalls)

	require.NoError(t, sink.Flush())
	assert.Len(t, mock.payloads, 2, "subsequent Flush after success must not re-ingest")
	assert.Equal(t, 1, mock.closeCalls, "Close must be called only once")
}

func TestKustoSink_FlushMarshalErrorRetainsBatchAndReturnsError(t *testing.T) {
	mock := &mockIngestor{}
	sink := newKustoSinkForTest(mock)

	ctx := context.Background()
	bad := sampleOutcome("TestBadFloat", 100)
	bad.DurationSec = math.NaN()

	require.NoError(t, sink.Record(ctx, sampleOutcome("TestValid", 100)))
	require.NoError(t, sink.Record(ctx, bad))
	require.NoError(t, sink.Record(ctx, sampleOutcome("TestAfterBad", 100)))

	err := sink.Flush()
	require.Error(t, err)
	var unsupportedErr *json.UnsupportedValueError
	assert.ErrorAs(t, err, &unsupportedErr)
	assert.Contains(t, err.Error(), "TestBadFloat")
	assert.Contains(t, err.Error(), "retained for retry")
	assert.Equal(t, 0, mock.calls, "FromReader must not be called when marshaling fails")
	assert.False(t, mock.closed, "ingestor must stay open on marshal failure")

	sink.mu.Lock()
	retained := append([]Outcome(nil), sink.buf...)
	sink.mu.Unlock()
	require.Len(t, retained, 3)
	assert.Equal(t, "TestValid", retained[0].TestName)
	assert.Equal(t, "TestBadFloat", retained[1].TestName)
	assert.Equal(t, "TestAfterBad", retained[2].TestName)
}

func TestKustoSink_FlushFailurePreservesConcurrentRecordsInOrder(t *testing.T) {
	ingestionErr := errors.New("ingestion timeout")
	recordedDuringFlush := make(chan error, 1)

	mock := &mockIngestor{}
	sink := newKustoSinkForTest(mock)
	ctx := context.Background()

	mock.onFromReader = func(call int) error {
		if call != 1 {
			return nil
		}
		go func() {
			recordedDuringFlush <- sink.Record(ctx, sampleOutcome("TestDuring", 100))
		}()
		select {
		case recErr := <-recordedDuringFlush:
			require.NoError(t, recErr)
		case <-time.After(5 * time.Second):
			t.Error("Record blocked while FromReader was in flight")
		}
		return ingestionErr
	}

	require.NoError(t, sink.Record(ctx, sampleOutcome("TestBefore", 100)))

	err := sink.Flush()
	require.ErrorIs(t, err, ingestionErr)
	assert.False(t, mock.closed)

	require.NoError(t, sink.Flush())
	require.Len(t, mock.payloads, 2)
	lines := strings.Split(strings.TrimSpace(mock.payloads[1]), "\n")
	require.Len(t, lines, 2)
	assert.Contains(t, lines[0], "TestBefore")
	assert.Contains(t, lines[1], "TestDuring")
	assert.True(t, mock.closed)
}

func TestKustoSink_FlushSuccessDrainsConcurrentRecordsBeforeClose(t *testing.T) {
	recordedDuringFlush := make(chan error, 1)

	mock := &mockIngestor{}
	sink := newKustoSinkForTest(mock)
	ctx := context.Background()

	mock.onFromReader = func(call int) error {
		if call != 1 {
			return nil
		}
		go func() {
			recordedDuringFlush <- sink.Record(ctx, sampleOutcome("TestSecond", 100))
		}()
		select {
		case recErr := <-recordedDuringFlush:
			require.NoError(t, recErr)
		case <-time.After(5 * time.Second):
			t.Error("Record blocked while FromReader was in flight")
		}
		return nil
	}

	require.NoError(t, sink.Record(ctx, sampleOutcome("TestFirst", 100)))

	require.NoError(t, sink.Flush())
	require.Len(t, mock.payloads, 2)
	assert.Contains(t, mock.payloads[0], "TestFirst")
	assert.Contains(t, mock.payloads[1], "TestSecond")
	assert.True(t, mock.closed)
	assert.Equal(t, 1, mock.closeCalls)

	err := sink.Record(ctx, sampleOutcome("TestAfterClose", 100))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already closed")
}

func TestKustoSink_FlushReturnsCloseErrorOnce(t *testing.T) {
	closeErr := errors.New("close failed")
	mock := &mockIngestor{closeErr: closeErr}
	sink := newKustoSinkForTest(mock)

	err := sink.Flush()
	require.Error(t, err)
	assert.ErrorIs(t, err, closeErr)
	assert.Equal(t, 1, mock.closeCalls)

	require.NoError(t, sink.Flush())
	assert.Equal(t, 1, mock.closeCalls)
}

func TestKustoSink_EndToEndMultiAndFlushAllRetry(t *testing.T) {
	prevEmitter := globalEmitter
	t.Cleanup(func() {
		globalEmitter = prevEmitter
	})

	jsonlPath := filepath.Join(t.TempDir(), "results.jsonl")
	jsonlSink, err := NewJSONLSink(jsonlPath)
	require.NoError(t, err)

	ingestionErr := errors.New("ingestion timeout")
	mock := &mockIngestor{err: ingestionErr}
	kustoSink := newKustoSinkForTest(mock)

	globalEmitter = &Multi{Emitters: []ResultEmitter{jsonlSink, kustoSink}}

	ctx := context.Background()
	require.NoError(t, globalEmitter.Record(ctx, sampleOutcome("TestE2E1", 200)))
	require.NoError(t, globalEmitter.Record(ctx, sampleOutcome("TestE2E2", 200)))

	oldStderr := os.Stderr
	r, w, pipeErr := os.Pipe()
	require.NoError(t, pipeErr)
	os.Stderr = w

	FlushAll()

	require.NoError(t, w.Close())
	os.Stderr = oldStderr

	var stderrBuf bytes.Buffer
	_, copyErr := io.Copy(&stderrBuf, r)
	require.NoError(t, copyErr)
	require.NoError(t, r.Close())

	assert.Contains(t, stderrBuf.String(), "ingestion timeout")
	assert.Contains(t, stderrBuf.String(), "retained for retry")
	assert.NotContains(t, stderrBuf.String(), "outcomes lost")
	assert.False(t, mock.closed)

	jsonlBytes, readErr := os.ReadFile(jsonlPath)
	require.NoError(t, readErr)
	jsonlLines := strings.Split(strings.TrimSpace(string(jsonlBytes)), "\n")
	require.Len(t, jsonlLines, 2)
	assert.Contains(t, jsonlLines[0], "TestE2E1")
	assert.Contains(t, jsonlLines[1], "TestE2E2")

	mock.mu.Lock()
	mock.err = nil
	mock.mu.Unlock()

	FlushAll()

	require.Len(t, mock.payloads, 2)
	kustoLines := strings.Split(strings.TrimSpace(mock.payloads[1]), "\n")
	require.Len(t, kustoLines, 2)
	assert.Contains(t, kustoLines[0], "TestE2E1")
	assert.Contains(t, kustoLines[1], "TestE2E2")
	assert.True(t, mock.closed)
	assert.Equal(t, 1, mock.closeCalls)
}

func TestKustoSink_ConcurrentFlushDoesNotCloseInFlight(t *testing.T) {
	ingestionErr := errors.New("ingestion timeout")
	started := make(chan struct{})
	release := make(chan struct{})

	mock := &mockIngestor{}
	sink := newKustoSinkForTest(mock)
	mock.onFromReader = func(call int) error {
		if call == 1 {
			close(started)
			<-release
			return ingestionErr
		}
		return nil
	}

	require.NoError(t, sink.Record(context.Background(), sampleOutcome("TestInFlight", 300)))

	errCh1 := make(chan error, 1)
	errCh2 := make(chan error, 1)
	go func() {
		errCh1 <- sink.Flush()
	}()

	<-started
	go func() {
		errCh2 <- sink.Flush()
	}()

	select {
	case err := <-errCh2:
		t.Fatalf("second Flush returned while first was in flight: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	mock.mu.Lock()
	closedWhileInFlight := mock.closed
	mock.mu.Unlock()
	assert.False(t, closedWhileInFlight)

	close(release)
	err1 := <-errCh1
	err2 := <-errCh2

	require.ErrorIs(t, err1, ingestionErr)
	require.NoError(t, err2)

	mock.mu.Lock()
	calls := mock.calls
	payloads := append([]string(nil), mock.payloads...)
	closed := mock.closed
	closeCalls := mock.closeCalls
	mock.mu.Unlock()

	assert.Equal(t, 2, calls)
	require.Len(t, payloads, 2)
	assert.Contains(t, payloads[1], "TestInFlight")
	assert.True(t, closed)
	assert.Equal(t, 1, closeCalls)
}

func TestKustoSink_SkipsLocalRuns(t *testing.T) {
	mock := &mockIngestor{}
	sink := newKustoSinkForTest(mock)

	ctx := context.Background()
	require.NoError(t, sink.Record(ctx, sampleOutcome("TestLocal", 0)))
	require.NoError(t, sink.Record(ctx, sampleOutcome("TestCI", 42)))

	require.NoError(t, sink.Flush())

	require.Len(t, mock.payloads, 1)
	payload := mock.payloads[0]
	assert.Contains(t, payload, "TestCI")
	assert.NotContains(t, payload, "TestLocal")
}

func TestInit_NoKustoWhenEnvUnset(t *testing.T) {
	globalOnce = sync.Once{}
	globalEmitter = nil
	globalErr = nil

	t.Setenv("E2E_KUSTO_URI", "")
	t.Setenv("E2E_RESULT_FILE", t.TempDir()+"/test-results.jsonl")

	emitter, err := Init()
	require.NoError(t, err)
	require.NotNil(t, emitter)

	multi, ok := emitter.(*Multi)
	require.True(t, ok, "expected *Multi emitter")
	assert.Len(t, multi.Emitters, 1, "only JSONL sink when E2E_KUSTO_URI is unset")

	t.Cleanup(func() {
		globalOnce = sync.Once{}
		globalEmitter = nil
		globalErr = nil
	})
}
