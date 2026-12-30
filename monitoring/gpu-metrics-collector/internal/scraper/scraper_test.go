// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package scraper

import (
	"maps"
	"strings"
	"testing"
	"time"
)

func TestParseExposition(t *testing.T) {
	t.Parallel()

	input := `# HELP DCGM_FI_DEV_ECC_DBE_VOL_TOTAL Total double-bit ECC errors
# TYPE DCGM_FI_DEV_ECC_DBE_VOL_TOTAL counter
DCGM_FI_DEV_ECC_DBE_VOL_TOTAL{gpu="0",UUID="GPU-abc"} 0
DCGM_FI_DEV_ECC_DBE_VOL_TOTAL{gpu="1",UUID="GPU-def"} 3
node_cpu_seconds_total{cpu="0",mode="idle"} 12345.67
`

	metrics, err := parseExposition(strings.NewReader(input))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(metrics) != 3 {
		t.Fatalf("expected 3 metrics, got %d", len(metrics))
	}

	if metrics[0].Name != "DCGM_FI_DEV_ECC_DBE_VOL_TOTAL" {
		t.Errorf("unexpected name: %s", metrics[0].Name)
	}
	if metrics[0].Labels["gpu"] != "0" {
		t.Errorf("unexpected gpu label: %s", metrics[0].Labels["gpu"])
	}
	if metrics[0].Value != 0 {
		t.Errorf("unexpected value: %f", metrics[0].Value)
	}

	if metrics[1].Value != 3 {
		t.Errorf("expected value 3, got %f", metrics[1].Value)
	}
}

func TestParseLabels_EscapedQuotes(t *testing.T) {
	t.Parallel()

	input := `DCGM_FI_DEV_GPU_UTIL{UUID="GPU-abc\"def",gpu="0"} 42`
	metrics, err := parseExposition(strings.NewReader(input))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(metrics) != 1 {
		t.Fatalf("expected 1 metric, got %d", len(metrics))
	}
	if metrics[0].Labels["UUID"] != `GPU-abc"def` {
		t.Errorf("unexpected UUID label: %q", metrics[0].Labels["UUID"])
	}
}

func TestParseLine_NoLabels(t *testing.T) {
	t.Parallel()

	m, err := parseLine("up 1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if m.Name != "up" || m.Value != 1 {
		t.Errorf("unexpected metric: %+v", m)
	}
}

func TestParseLabels_QuotedBracesAndCommas(t *testing.T) {
	t.Parallel()

	input := "DCGM_FI_DEV_ECC_DBE_VOL_TOTAL{gpu=\"0\"} 7\nexporter_info{message=\"a}b\",detail=\"x,y\\nz\\\\\\\"}\"} 1\n"
	metrics, err := parseExposition(strings.NewReader(input))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(metrics) != 2 {
		t.Fatalf("expected 2 metrics, got %d", len(metrics))
	}
	if metrics[0].Name != "DCGM_FI_DEV_ECC_DBE_VOL_TOTAL" || metrics[0].Labels["gpu"] != "0" || metrics[0].Value != 7 {
		t.Errorf("unexpected first metric: %+v", metrics[0])
	}
	if metrics[1].Name != "exporter_info" || metrics[1].Value != 1 {
		t.Errorf("unexpected second metric: %+v", metrics[1])
	}
	if metrics[1].Labels["message"] != "a}b" {
		t.Errorf("unexpected message label: %q", metrics[1].Labels["message"])
	}
	if metrics[1].Labels["detail"] != "x,y\nz\\\"}" {
		t.Errorf("unexpected detail label: %q", metrics[1].Labels["detail"])
	}
}

func TestParseLine_QuotedMetricAndLabelNames(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		line      string
		wantName  string
		wantLabel map[string]string
		wantValue float64
		wantTS    time.Time
	}{
		{
			name:      "quoted metric name only",
			line:      `{"driver.version"} 1`,
			wantName:  "driver.version",
			wantLabel: map[string]string{},
			wantValue: 1,
		},
		{
			name:      "quoted metric name with trailing comma",
			line:      `{"driver.version",} 1`,
			wantName:  "driver.version",
			wantLabel: map[string]string{},
			wantValue: 1,
		},
		{
			name:      "quoted metric name with mixed labels",
			line:      `{"driver.version", gpu="0", "driver.branch"="r550"} 2`,
			wantName:  "driver.version",
			wantLabel: map[string]string{"gpu": "0", "driver.branch": "r550"},
			wantValue: 2,
		},
		{
			name:      "unquoted metric name with quoted labels",
			line:      `DCGM_FI_DEV_XID_ERRORS{"gpu.id"="0", "err.code"="48"} 1`,
			wantName:  "DCGM_FI_DEV_XID_ERRORS",
			wantLabel: map[string]string{"gpu.id": "0", "err.code": "48"},
			wantValue: 1,
		},
		{
			name:      "utf8 metric and label names with timestamp",
			line:      `{"gpu.温度", "主机"="node-1"} 42.5 1700000000000`,
			wantName:  "gpu.温度",
			wantLabel: map[string]string{"主机": "node-1"},
			wantValue: 42.5,
			wantTS:    time.UnixMilli(1700000000000),
		},
		{
			name:      "escaped characters and braces in quoted names",
			line:      `{"a}b\"c\\d\ne", "k,1"="v}1"} 1`,
			wantName:  "a}b\"c\\d\ne",
			wantLabel: map[string]string{"k,1": "v}1"},
			wantValue: 1,
		},
		{
			name:      "metric name via unquoted __name__ label",
			line:      `{__name__="driver.version", "gpu.id"="0"} 1`,
			wantName:  "driver.version",
			wantLabel: map[string]string{"gpu.id": "0"},
			wantValue: 1,
		},
		{
			name:      "metric name via quoted __name__ label",
			line:      `{"__name__"="driver.version", gpu="0"} 1`,
			wantName:  "driver.version",
			wantLabel: map[string]string{"gpu": "0"},
			wantValue: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseLine(tc.line)
			if err != nil {
				t.Fatalf("parseLine(%q) unexpected error: %v", tc.line, err)
			}
			if got.Name != tc.wantName {
				t.Errorf("Name = %q, want %q", got.Name, tc.wantName)
			}
			if !maps.Equal(got.Labels, tc.wantLabel) {
				t.Errorf("Labels = %v, want %v", got.Labels, tc.wantLabel)
			}
			if got.Value != tc.wantValue {
				t.Errorf("Value = %v, want %v", got.Value, tc.wantValue)
			}
			if !got.Timestamp.Equal(tc.wantTS) {
				t.Errorf("Timestamp = %v, want %v", got.Timestamp, tc.wantTS)
			}
		})
	}
}

func TestParseLine_RejectsMalformedLabels(t *testing.T) {
	t.Parallel()

	cases := []string{
		`probe{broken} 1`,
		`probe{gpu="0",broken} 1`,
		`probe{gpu=0} 1`,
		`probe{gpu="0" mode="x"} 1`,
		`probe{gpu="unterminated} 1`,
		`probe{1bad="0"} 1`,
		`probe{gpu="0"} 1 1700000000000 extra`,
		`{} 1`,
		`{""} 1`,
		`{gpu="0"} 1`,
		`{"driver.version"="550"} 1`,
		`probe{""="1"} 1`,
		`probe{"extra"} 1`,
		`{"driver.version","other.metric"} 1`,
		`{"driver.version" gpu="0"} 1`,
		`{"unterminated} 1`,
		`{__name__=""} 1`,
		"{\"\xff\"} 1",
		"probe{\"\xff\"=\"1\"} 1",
		"probe{gpu=\"\xff\"} 1",
	}
	for _, line := range cases {
		if _, err := parseLine(line); err == nil {
			t.Errorf("expected parseLine(%q) to fail", line)
		}
	}
}

func TestParseLine_RejectsDuplicateLabels(t *testing.T) {
	t.Parallel()

	cases := []string{
		`DCGM_FI_DEV_XID_ERRORS{err_code="0",err_code ="48"} 1`,
		`DCGM_FI_DEV_XID_ERRORS{err_code="0",err_code="0"} 1`,
		`DCGM_FI_DEV_XID_ERRORS{err_code="0","err_code"="48"} 1`,
		`{"driver.version","gpu.id"="0","gpu.id"="1"} 1`,
		`DCGM_FI_DEV_XID_ERRORS{__name__="other"} 1`,
		`{"driver.version",__name__="other"} 1`,
		`{__name__="a","__name__"="b"} 1`,
	}
	for _, line := range cases {
		_, err := parseLine(line)
		if err == nil {
			t.Errorf("expected parseLine(%q) to reject duplicate label", line)
			continue
		}
		if !strings.Contains(err.Error(), "duplicate label name") {
			t.Errorf("parseLine(%q) error = %q, want duplicate label name", line, err)
		}
	}
}
