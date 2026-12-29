// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package results

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-kusto-go/azkustodata"
	"github.com/Azure/azure-kusto-go/azkustoingest"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
)

const (
	kustoTable   = "TestOutcomes"
	kustoMapping = "TestOutcomesMapping"
)

type Ingestor interface {
	FromReader(ctx context.Context, reader io.Reader, options ...azkustoingest.FileOption) (*azkustoingest.Result, error)
	Close() error
}

type KustoSink struct {
	ingestor Ingestor
	flushMu  sync.Mutex
	mu       sync.Mutex
	buf      []Outcome
	closed   bool
}

func NewKustoSink(endpoint, database string) (*KustoSink, error) {
	cred, err := azidentity.NewDefaultAzureCredential(nil)
	if err != nil {
		return nil, fmt.Errorf("results: kusto credential: %w", err)
	}

	kcsb := azkustodata.NewConnectionStringBuilder(endpoint).WithTokenCredential(cred)

	ingestor, err := azkustoingest.NewManaged(kcsb,
		azkustoingest.WithDefaultDatabase(database),
		azkustoingest.WithDefaultTable(kustoTable),
	)
	if err != nil {
		return nil, fmt.Errorf("results: kusto managed ingestor: %w", err)
	}

	return &KustoSink{ingestor: ingestor}, nil
}

func newKustoSinkForTest(ingestor Ingestor) *KustoSink {
	return &KustoSink{ingestor: ingestor}
}

func (k *KustoSink) Record(_ context.Context, o Outcome) error {
	if o.RunID == 0 {
		return nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return fmt.Errorf("results: kusto sink already closed")
	}
	k.buf = append(k.buf, o)
	return nil
}

func (k *KustoSink) Flush() error {
	k.flushMu.Lock()
	defer k.flushMu.Unlock()

	for {
		k.mu.Lock()
		if k.closed {
			k.mu.Unlock()
			return nil
		}
		if len(k.buf) == 0 {
			k.closed = true
			k.mu.Unlock()
			return k.closeIngestor()
		}
		outcomes := k.buf
		k.buf = nil
		k.mu.Unlock()

		if err := k.ingestBatch(outcomes); err != nil {
			k.restore(outcomes)
			return err
		}
	}
}

func (k *KustoSink) ingestBatch(outcomes []Outcome) error {
	payload, err := marshalOutcomes(outcomes)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err = k.ingestor.FromReader(ctx, strings.NewReader(payload),
		azkustoingest.FileFormat(azkustoingest.MultiJSON),
		azkustoingest.IngestionMappingRef(kustoMapping, azkustoingest.MultiJSON),
	)
	if err != nil {
		return fmt.Errorf("results: kusto ingestion failed (%d outcomes retained for retry): %w", len(outcomes), err)
	}
	return nil
}

func marshalOutcomes(outcomes []Outcome) (string, error) {
	var buf strings.Builder
	for i, o := range outcomes {
		b, err := json.Marshal(o)
		if err != nil {
			return "", fmt.Errorf("results: kusto marshal outcome %q (%d outcomes retained for retry): %w", o.TestName, len(outcomes), err)
		}
		if i > 0 {
			buf.WriteByte('\n')
		}
		buf.Write(b)
	}
	return buf.String(), nil
}

func (k *KustoSink) restore(outcomes []Outcome) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.buf = append(outcomes, k.buf...)
}

func (k *KustoSink) closeIngestor() error {
	if err := k.ingestor.Close(); err != nil {
		return fmt.Errorf("results: kusto ingestor close: %w", err)
	}
	return nil
}
