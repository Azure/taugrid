// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package portalapi

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/Azure/taugrid/portal/internal/expapi"
)

func TestHistoryCursorAuthenticationAndValidation(t *testing.T) {
	for _, path := range []string{"/api/portal/runs?window=24h", "/api/portal/ray?window=24h"} {
		t.Run(path, func(t *testing.T) {
			key := []byte("0123456789abcdef0123456789abcdef")
			history := &pagedHistoryReader{}
			options := Options{
				Stellar: expapi.Options{Source: "kusto", CursorSigningKey: key},
				Cluster: ClusterOptions{Cluster: "cluster-a"},
				Runs:    RunsOptions{Reader: &stubRunsReader{}, History: history, HistoryLimit: 1},
				Ray:     RayOptions{Reader: &stubRayReader{}},
			}
			server, err := NewServer(options)
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			var page struct {
				Next string `json:"historyNextCursor"`
			}
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil || page.Next == "" {
				t.Fatalf("first page = %d %s", rec.Code, rec.Body.String())
			}
			token, err := base64.RawURLEncoding.DecodeString(page.Next)
			if err != nil || len(token) <= sha256.Size {
				t.Fatalf("invalid token: %v", err)
			}
			var payload historyPageCursor
			if err := json.Unmarshal(token[:len(token)-sha256.Size], &payload); err != nil {
				t.Fatal(err)
			}
			payload.Start = payload.Start.AddDate(1, 0, 0)
			payload.End = payload.End.AddDate(1, 0, 0)
			changed, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			tampered := base64.RawURLEncoding.EncodeToString(append(changed, token[len(token)-sha256.Size:]...))
			payload.Version = 1
			legacy, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			signedLegacy := server.stellar.EncodeScopedCursor("tau.portal.history.v2", legacy)
			payload.Version = 2
			valid, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			rec = httptest.NewRecorder()
			server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
				path+"&cursor="+url.QueryEscape(server.stellar.EncodeScopedCursor("tau.portal.history.v2", valid)), nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("signed valid cursor = %d %s", rec.Code, rec.Body.String())
			}
			payload.After.DurableID = " "
			invalid, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			for name, cursor := range map[string]string{
				"tampered":        tampered,
				"unsigned legacy": base64.RawURLEncoding.EncodeToString(legacy),
				"signed legacy":   signedLegacy,
				"whitespace ID":   server.stellar.EncodeScopedCursor("tau.portal.history.v2", invalid),
				"wrong domain":    server.stellar.EncodeScopedCursor("other", valid),
				"v2 domain":       server.stellar.EncodeScopedCursor("", valid),
			} {
				calls := len(history.scopes)
				rec = httptest.NewRecorder()
				server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+"&cursor="+url.QueryEscape(cursor), nil))
				if rec.Code != http.StatusBadRequest || len(history.scopes) != calls {
					t.Errorf("%s: status=%d body=%s scopes=%+v", name, rec.Code, rec.Body.String(), history.scopes)
				}
			}
			replica, err := NewServer(options)
			if err != nil {
				t.Fatal(err)
			}
			rec = httptest.NewRecorder()
			replica.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+"&cursor="+url.QueryEscape(page.Next), nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("shared-key continuation = %d %s", rec.Code, rec.Body.String())
			}
			options.Stellar.CursorSigningKey = []byte("fedcba9876543210fedcba9876543210")
			other, err := NewServer(options)
			if err != nil {
				t.Fatal(err)
			}
			rec = httptest.NewRecorder()
			other.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+"&cursor="+url.QueryEscape(page.Next), nil))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("different-key continuation = %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}
