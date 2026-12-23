// Package wire is the HTTP plumbing the gateway clients share.
package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Doer sends a request: *http.Client, or anything that wraps one.
type Doer interface {
	Do(*http.Request) (*http.Response, error)
}

// DefaultClient: 30 s, because a gateway under load is slow rather than
// broken, and a timeout that fires early turns a payment that worked into a
// confusing error while the payer waits.
func DefaultClient() Doer { return &http.Client{Timeout: 30 * time.Second} }

// MaxBody caps a gateway's answer: an HTML error page must not be read into
// memory without limit.
const MaxBody = 1 << 20

// Response is a gateway's answer.
type Response struct {
	Status int
	Body   []byte
}

// OK reports a 2xx answer.
func (r Response) OK() bool { return r.Status >= 200 && r.Status < 300 }

// Do sends one request and reads the answer. A network failure is an error;
// any HTTP status is returned for the caller to judge.
func Do(ctx context.Context, d Doer, method, endpoint string, header http.Header, body io.Reader) (Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return Response{}, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
	resp, err := d.Do(req)
	if err != nil {
		return Response{}, fmt.Errorf("gateway unreachable: %w", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, MaxBody))
	if err != nil {
		return Response{}, fmt.Errorf("read gateway answer: %w", err)
	}
	return Response{Status: resp.StatusCode, Body: b}, nil
}

// JSON sends v as a JSON body.
func JSON(ctx context.Context, d Doer, method, endpoint string, header http.Header, v any) (Response, error) {
	if header == nil {
		header = http.Header{}
	}
	var body io.Reader
	if v != nil {
		b, err := json.Marshal(v)
		if err != nil {
			return Response{}, err
		}
		body = bytes.NewReader(b)
		header.Set("Content-Type", "application/json")
	}
	return Do(ctx, d, method, endpoint, header, body)
}

// Form posts form values.
func Form(ctx context.Context, d Doer, endpoint string, form url.Values) (Response, error) {
	h := http.Header{}
	h.Set("Content-Type", "application/x-www-form-urlencoded")
	return Do(ctx, d, http.MethodPost, endpoint, h, strings.NewReader(form.Encode()))
}

// Snippet is the start of a body for an error message, without newlines.
func Snippet(b []byte) string {
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// Base trims a base URL's trailing slash.
func Base(u string) string { return strings.TrimRight(u, "/") }
