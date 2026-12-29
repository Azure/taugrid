// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package expkusto_test

import (
	"strings"
	"testing"

	"github.com/Azure/taugrid/core/expkusto"
	"github.com/Azure/taugrid/core/kustoquery"
)

func TestStoredRunIdentityRoundTripsAcrossKustoReads(t *testing.T) {
	for _, test := range []struct{ id, literal string }{
		{"ordinary", "'ordinary'"},
		{`legacy\`, `@'legacy\'`},
		{"trainer's-run", "@'trainer''s-run'"},
	} {
		t.Run(test.id, func(t *testing.T) {
			// Ordinary strings have the same Kusto representation with or without @.
			if encoded := kustoquery.QuoteString(test.id); encoded != test.literal && strings.TrimPrefix(encoded, "@") != test.literal {
				t.Fatalf("stored ID %q encoded as %q, want %q", test.id, encoded, test.literal)
			}
			check := func(query string, err error, predicates ...string) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
				for _, predicate := range predicates {
					if !strings.Contains(query, predicate+test.literal) {
						_, rest, _ := strings.Cut(query, predicate)
						line, _, _ := strings.Cut(rest, "\n")
						t.Errorf("query did not round-trip %q in %s: %s", test.id, predicate, line)
					}
				}
			}
			group := ""
			opts := expkusto.CatalogQueryOptions{
				WorkspaceID: "workspace-a", Project: "project-a", Target: test.id, TargetType: "run", RunIDs: []string{test.id},
				ExactRunGroupID: &group, ExactRun: true,
			}
			query, err := expkusto.BuildRunCatalogQuery(opts)
			check(query, err, "run_id == ", "run_id in (")
			opts.RunIdentities = []expkusto.CatalogRunIdentity{{
				Project: "project-a", ExperimentID: "experiment-a", RunID: test.id, RunGroupID: &group,
			}}
			query, err = expkusto.BuildSeriesCatalogQuery(opts)
			check(query, err, "and run_id == ", "run_id in (")
			query, err = expkusto.BuildRunCatalogQuery(expkusto.CatalogQueryOptions{
				RunIdentities: opts.RunIdentities, ExactRun: true,
			})
			check(query, err, "and run_id == ")
			query, err = expkusto.BuildRunCatalogQuery(expkusto.CatalogQueryOptions{
				Project: "project-a", AfterAt: "2026-09-10T18:00:00Z", AfterProject: "project-a",
				AfterRunID: test.id, AfterRunGroupID: &group,
			})
			check(query, err, "strcmp(run_id, ", "run_id == ")
			query, err = expkusto.BuildTypedMetricsQuery(expkusto.MetricsQueryOptions{
				WorkspaceID: opts.WorkspaceID, Project: opts.Project, ExactExperimentID: "experiment-a",
				RunIDs: opts.RunIDs, ExactRunGroupID: &group, ExactRun: true,
			})
			check(query, err, "run_id in (")
		})
	}
}
