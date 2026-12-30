// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package scraper

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type Metric struct {
	Name      string
	Labels    map[string]string
	Value     float64
	Timestamp time.Time
}

type ScrapeTarget struct {
	Name                  string        `yaml:"name"`
	URL                   string        `yaml:"url"`
	Required              bool          `yaml:"required,omitempty"`
	AvailabilityCondition string        `yaml:"availabilityCondition,omitempty"`
	UnavailableFor        time.Duration `yaml:"unavailableFor,omitempty"`
	AvailableFor          time.Duration `yaml:"availableFor,omitempty"`
}

const (
	DefaultUnavailableFor = 2 * time.Minute
	DefaultAvailableFor   = 1 * time.Minute
)

func (t ScrapeTarget) UnavailableWindow() time.Duration {
	if t.UnavailableFor > 0 {
		return t.UnavailableFor
	}
	return DefaultUnavailableFor
}

func (t ScrapeTarget) AvailableWindow() time.Duration {
	if t.AvailableFor > 0 {
		return t.AvailableFor
	}
	return DefaultAvailableFor
}

type TargetStatus struct {
	Target  ScrapeTarget
	OK      bool
	SafeURL string
	Err     string
}

type ScrapeResult struct {
	Metrics  []Metric
	Statuses []TargetStatus
}

type Scraper struct {
	targets []ScrapeTarget
	client  *http.Client
}

func New(targets []ScrapeTarget) *Scraper {
	return &Scraper{
		targets: targets,
		client: &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        10,
				MaxIdleConnsPerHost: 2,
				IdleConnTimeout:     30 * time.Second,
			},
		},
	}
}

func (s *Scraper) Scrape(ctx context.Context) (ScrapeResult, error) {
	type result struct {
		metrics []Metric
		err     error
		target  ScrapeTarget
	}

	ch := make(chan result, len(s.targets))
	for _, t := range s.targets {
		go func(t ScrapeTarget) {
			metrics, err := s.scrapeTarget(ctx, t)
			ch <- result{metrics: metrics, err: err, target: t}
		}(t)
	}

	out := ScrapeResult{Statuses: make([]TargetStatus, 0, len(s.targets))}
	for range s.targets {
		r := <-ch
		safeURL := SafeURL(r.target.URL)
		status := TargetStatus{Target: r.target, OK: r.err == nil, SafeURL: safeURL}
		if r.err != nil {
			status.Err = redactError(r.err, r.target.URL, safeURL)
			slog.Warn("scrape target unavailable",
				"target", r.target.Name,
				"url", safeURL,
				"required", r.target.Required,
				"error", status.Err)
		} else {
			out.Metrics = append(out.Metrics, r.metrics...)
		}
		out.Statuses = append(out.Statuses, status)
	}
	return out, nil
}

func SafeURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "<redacted-url>"
	}
	safe := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}
	return safe.String()
}

func redactError(err error, rawURL, safeURL string) string {
	msg := err.Error()
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		msg = urlErr.Err.Error()
	}
	if rawURL != "" {
		msg = strings.ReplaceAll(msg, rawURL, safeURL)
	}
	if u, parseErr := url.Parse(rawURL); parseErr == nil {
		if u.User != nil {
			msg = strings.ReplaceAll(msg, u.User.String(), "<redacted>")
		}
		if u.RawQuery != "" {
			msg = strings.ReplaceAll(msg, u.RawQuery, "<redacted>")
		}
	}
	return truncate(msg, maxErrorLength)
}

const maxErrorLength = 200

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

func (s *Scraper) scrapeTarget(ctx context.Context, target ScrapeTarget) ([]Metric, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.URL, nil)
	if err != nil {
		return nil, err
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}

	metrics, err := parseExposition(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("target %q exposition: %w", target.Name, err)
	}
	return metrics, nil
}

func parseExposition(r io.Reader) ([]Metric, error) {
	var metrics []Metric
	scanner := bufio.NewScanner(r)
	lineNumber := 0

	for scanner.Scan() {
		lineNumber++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		m, err := parseLine(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNumber, err)
		}
		metrics = append(metrics, m)
	}

	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(metrics) == 0 {
		return nil, errors.New("no valid metrics")
	}
	return metrics, nil
}

func parseLine(line string) (Metric, error) {
	var m Metric

	nameEnd := 0
	for nameEnd < len(line) && line[nameEnd] != '{' && line[nameEnd] != ' ' && line[nameEnd] != '\t' {
		nameEnd++
	}
	name := line[:nameEnd]
	rest := strings.TrimLeft(line[nameEnd:], " \t")

	if name != "" {
		if !isValidMetricName(name) {
			return m, fmt.Errorf("invalid metric name %q", name)
		}
		m.Name = name
	}

	if strings.HasPrefix(rest, "{") {
		resolvedName, labels, afterLabels, err := parseLabelBlock(rest, m.Name)
		if err != nil {
			return m, err
		}
		m.Name = resolvedName
		m.Labels = labels
		rest = strings.TrimLeft(afterLabels, " \t")
	}

	if m.Name == "" {
		return m, fmt.Errorf("missing metric name")
	}

	parts := strings.Fields(rest)
	if len(parts) == 0 {
		return m, fmt.Errorf("missing value")
	}

	val, err := strconv.ParseFloat(parts[0], 64)
	if err != nil {
		return m, fmt.Errorf("parsing value: %w", err)
	}
	m.Value = val
	if len(parts) > 2 {
		return m, fmt.Errorf("unexpected trailing tokens")
	}
	if len(parts) == 2 {
		millis, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return m, fmt.Errorf("parsing timestamp: %w", err)
		}
		m.Timestamp = time.UnixMilli(millis)
	}

	return m, nil
}

func isValidMetricName(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLetter && c != '_' && c != ':' {
				return false
			}
		} else if !isLetter && !isDigit && c != '_' && c != ':' {
			return false
		}
	}
	return true
}

func isValidLabelName(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLetter && c != '_' {
				return false
			}
		} else if !isLetter && !isDigit && c != '_' {
			return false
		}
	}
	return true
}

func isValidUTF8Name(s string) bool {
	return len(s) > 0 && utf8.ValidString(s)
}

func parseQuotedString(s string, start int) (string, int, error) {
	if start >= len(s) || s[start] != '"' {
		return "", start, fmt.Errorf("expected opening quote")
	}

	var out strings.Builder
	i := start + 1
	for i < len(s) {
		c := s[i]
		if c == '\\' {
			i++
			if i >= len(s) {
				return "", i, fmt.Errorf("unterminated escape")
			}
			switch s[i] {
			case '\\':
				out.WriteByte('\\')
			case '"':
				out.WriteByte('"')
			case 'n':
				out.WriteByte('\n')
			default:
				return "", i, fmt.Errorf("invalid escape \\%c", s[i])
			}
			i++
			continue
		}
		if c == '"' {
			return out.String(), i + 1, nil
		}
		out.WriteByte(c)
		i++
	}
	return "", i, fmt.Errorf("unterminated quoted string")
}

func parseLabelBlock(s, metricName string) (string, map[string]string, string, error) {
	if len(s) == 0 || s[0] != '{' {
		return "", nil, "", fmt.Errorf("expected '{' to start label block")
	}

	labels := make(map[string]string)
	i := 1
	firstEntry := true
	skipSpace := func() {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
	}

	for {
		skipSpace()
		if i >= len(s) {
			return "", nil, "", fmt.Errorf("unterminated label block")
		}
		if s[i] == '}' {
			return metricName, labels, s[i+1:], nil
		}

		var key string
		quotedKey := false
		if s[i] == '"' {
			quotedKey = true
			var err error
			key, i, err = parseQuotedString(s, i)
			if err != nil {
				return "", nil, "", fmt.Errorf("invalid quoted name: %w", err)
			}
		} else {
			keyStart := i
			for i < len(s) && s[i] != '=' && s[i] != ',' && s[i] != '}' && s[i] != ' ' && s[i] != '\t' {
				i++
			}
			key = s[keyStart:i]
		}

		skipSpace()
		if quotedKey && firstEntry && metricName == "" && i < len(s) && (s[i] == ',' || s[i] == '}') {
			if !isValidUTF8Name(key) {
				return "", nil, "", fmt.Errorf("invalid metric name %q", key)
			}
			metricName = key
			firstEntry = false
			if s[i] == '}' {
				return metricName, labels, s[i+1:], nil
			}
			i++ // consume ','
			continue
		}
		firstEntry = false

		if quotedKey {
			if !isValidUTF8Name(key) {
				return "", nil, "", fmt.Errorf("invalid label name %q", key)
			}
		} else if !isValidLabelName(key) {
			return "", nil, "", fmt.Errorf("invalid label name %q", key)
		}

		if i >= len(s) || s[i] != '=' {
			return "", nil, "", fmt.Errorf("invalid label pair %q: missing '='", key)
		}
		i++ // consume '='

		skipSpace()
		if i >= len(s) || s[i] != '"' {
			return "", nil, "", fmt.Errorf("invalid label %q: value must be quoted", key)
		}
		val, next, err := parseQuotedString(s, i)
		if err != nil {
			return "", nil, "", fmt.Errorf("invalid label %q: %w", key, err)
		}
		if !utf8.ValidString(val) {
			return "", nil, "", fmt.Errorf("invalid label %q: invalid UTF-8 value", key)
		}
		i = next

		if key == "__name__" {
			if metricName != "" {
				return "", nil, "", fmt.Errorf("duplicate label name %q", key)
			}
			if !isValidUTF8Name(val) {
				return "", nil, "", fmt.Errorf("invalid metric name %q", val)
			}
			metricName = val
		} else {
			if _, exists := labels[key]; exists {
				return "", nil, "", fmt.Errorf("duplicate label name %q", key)
			}
			labels[key] = val
		}

		skipSpace()
		if i >= len(s) {
			return "", nil, "", fmt.Errorf("unterminated label block")
		}
		switch s[i] {
		case ',':
			i++
		case '}':
			return metricName, labels, s[i+1:], nil
		default:
			return "", nil, "", fmt.Errorf("invalid label block: expected ',' or '}'")
		}
	}
}
