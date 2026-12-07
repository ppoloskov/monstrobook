package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	requestTimeout         = 10 * time.Second
	maxResponseBytes       = 8 << 20
	detailFetchConcurrency = 5
)

type httpStatusError struct {
	StatusCode int
	RetryAfter string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("provider returned HTTP %d", e.StatusCode)
}

func isNotFoundError(err error) bool {
	var statusErr *httpStatusError
	return errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusNotFound
}

// getter fetches JSON from a provider with one client.
type getter struct{ client *http.Client }

// body GETs endpoint and returns the body of a 2xx answer. A body over
// maxResponseBytes is an error, never a truncated read.
func (g getter) body(ctx context.Context, endpoint string, header http.Header) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	request.Header.Set("Accept", "application/json")
	for name, values := range header {
		request.Header[name] = values
	}
	response, err := g.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, &httpStatusError{
			StatusCode: response.StatusCode,
			RetryAfter: response.Header.Get("Retry-After"),
		}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxResponseBytes {
		return nil, errors.New("provider response too large")
	}
	return body, nil
}

// fetchJSON GETs endpoint and decodes JSON into T. A field of another type than
// T expects stays zero, as an absent one does: providers drift, and one odd
// field must not lose the whole answer.
func fetchJSON[T any](ctx context.Context, g getter, endpoint string) (T, error) {
	var target T
	body, err := g.body(ctx, endpoint, nil)
	if err != nil {
		return target, err
	}
	var mistyped *json.UnmarshalTypeError
	if err := json.Unmarshal(body, &target); err != nil && !errors.As(err, &mistyped) {
		return target, err
	}
	return target, nil
}

// queryURL appends non-empty key/value pairs to base as URL query parameters.
func queryURL(base string, pairs ...string) string {
	q := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			q.Set(pairs[i], pairs[i+1])
		}
	}
	if len(q) == 0 {
		return base
	}
	sep := "?"
	if strings.Contains(base, "?") {
		sep = "&"
	}
	if strings.HasSuffix(base, "?") || strings.HasSuffix(base, "&") {
		sep = ""
	}
	return base + sep + q.Encode()
}

type namedItem struct {
	Name string `json:"name"`
}

func joinNames(items []namedItem) string {
	var names []string
	for _, item := range items {
		if name := strings.TrimSpace(item.Name); name != "" {
			names = append(names, name)
		}
	}
	return strings.Join(names, ", ")
}

// rawText is the text of a JSON string or number, "" for anything else.
func rawText(raw json.RawMessage) string {
	var text looseText
	_ = text.UnmarshalJSON(raw) // never fails
	return string(text)
}

// before is s up to the first separator, or all of s.
func before(s, separator string) string {
	head, _, _ := strings.Cut(s, separator)
	return head
}

// uniqueTrimmed trims values and drops empty and repeated ones, in order.
func uniqueTrimmed(values []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" && !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	return out
}

// jsonString is s as a JSON string, for an ID field; empty s is no ID.
func jsonString(s string) json.RawMessage {
	if s == "" {
		return nil
	}
	raw, _ := json.Marshal(s) // a string always marshals
	return raw
}

func ptr[T any](v T) *T { return &v }

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func appendUnique(dst []string, val string) []string {
	if val != "" && !slices.Contains(dst, val) {
		return append(dst, val)
	}
	return dst
}

// mapBounded runs fn on each item using at most limit concurrent goroutines,
// preserving order. Remaining items are skipped once ctx is cancelled.
func mapBounded[T, R any](ctx context.Context, limit int, items []T, fn func(context.Context, T) R) []R {
	if len(items) == 0 {
		return nil
	}
	if limit <= 0 {
		limit = 1
	}
	results := make([]R, len(items))
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i, item := range items {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return results
		}
		if ctx.Err() != nil {
			<-sem
			break
		}
		wg.Go(func() {
			defer func() { <-sem }()
			results[i] = fn(ctx, item)
		})
	}
	wg.Wait()
	return results
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func parseRetryAfter(header string, fallback, max time.Duration) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(header))
	if err != nil || secs <= 0 {
		return fallback
	}
	d := time.Duration(secs) * time.Second
	if max > 0 && d > max {
		return max
	}
	return d
}
