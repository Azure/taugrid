// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package portalapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/Azure/taugrid/core/expkusto"
	"github.com/Azure/taugrid/core/runs"
	"github.com/Azure/taugrid/portal/internal/historyrange"
)

type historyPageCursor struct {
	Version   int                       `json:"v"`
	Endpoint  string                    `json:"endpoint"`
	Table     string                    `json:"table"`
	Workspace string                    `json:"workspace"`
	Cluster   string                    `json:"cluster"`
	Namespace string                    `json:"namespace"`
	Queue     string                    `json:"queue"`
	Kind      string                    `json:"kind"`
	Limit     int                       `json:"limit"`
	Window    time.Duration             `json:"window"`
	Custom    bool                      `json:"custom"`
	Start     time.Time                 `json:"start"`
	End       time.Time                 `json:"end"`
	After     expkusto.RunHistoryCursor `json:"after"`
}

func (s *Server) encodeHistoryCursor(endpoint string, scope runs.HistoryScope, selected historyrange.Range, after *expkusto.RunHistoryCursor) (string, error) {
	if after == nil {
		return "", nil
	}
	payload := historyPageCursor{
		Version: 2, Endpoint: endpoint, Table: scope.Table, Workspace: scope.WorkspaceID,
		Cluster: scope.Cluster, Namespace: scope.Namespace, Queue: scope.LocalQueue, Kind: scope.Kind, Limit: scope.Limit,
		Window: selected.Window, Custom: selected.Custom, Start: selected.Start.UTC(), End: selected.End.UTC(), After: *after,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encode history cursor: %w", err)
	}
	return s.stellar.EncodeScopedCursor("tau.portal.history.v2", raw), nil
}

func (s *Server) decodeHistoryCursor(values url.Values, endpoint string, scope *runs.HistoryScope, selected *historyrange.Range) error {
	valuesForCursor, exists := values["cursor"]
	if !exists {
		return nil
	}
	if len(valuesForCursor) != 1 || len(valuesForCursor[0]) == 0 || len(valuesForCursor[0]) > 4096 {
		return fmt.Errorf("invalid history cursor")
	}
	raw, err := s.stellar.DecodeScopedCursor("tau.portal.history.v2", valuesForCursor[0])
	if err != nil {
		return fmt.Errorf("invalid history cursor")
	}
	var cursor historyPageCursor
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cursor); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return fmt.Errorf("invalid history cursor")
	}
	if cursor.Version != 2 || cursor.Endpoint != endpoint || cursor.Table != scope.Table ||
		cursor.Workspace != scope.WorkspaceID || cursor.Cluster != scope.Cluster || cursor.Namespace != scope.Namespace ||
		cursor.Queue != scope.LocalQueue || cursor.Kind != scope.Kind || cursor.Limit != scope.Limit ||
		cursor.Window != selected.Window || cursor.Custom != selected.Custom ||
		cursor.After.ObservedAt.IsZero() || strings.TrimSpace(cursor.After.DurableID) == "" ||
		cursor.After.DurableID != strings.TrimSpace(cursor.After.DurableID) {
		return fmt.Errorf("history cursor does not match this query")
	}
	if selected.Custom {
		if !cursor.Start.Equal(selected.Start) || !cursor.End.Equal(selected.End) {
			return fmt.Errorf("history cursor does not match this range")
		}
	} else if selected.Window != 0 {
		if cursor.Start.IsZero() || cursor.End.IsZero() || cursor.End.Sub(cursor.Start) != selected.Window {
			return fmt.Errorf("history cursor has an invalid window")
		}
		selected.Start, selected.End = cursor.Start, cursor.End
	} else if !cursor.Start.IsZero() || !cursor.End.IsZero() {
		return fmt.Errorf("history cursor does not match this range")
	}
	scope.Start, scope.End, scope.After = selected.Start, selected.End, &cursor.After
	return nil
}
