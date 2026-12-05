package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
)

// WriteJSON encodes v as JSON with the given HTTP status code.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// DecodeJSON decodes a bounded JSON request body (1 MiB max).
func DecodeJSON(r *http.Request, dst any, allowEmpty bool) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	err := dec.Decode(dst)
	if allowEmpty && errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// DoHTTP sends a JSON HTTP request with optional bearer auth and checks for 2xx.
func DoHTTP(ctx context.Context, client *http.Client, label, method, fullURL, token string, reqBody any) (*http.Response, error) {
	req, err := newJSONRequest(ctx, method, fullURL, reqBody)
	if err != nil {
		return nil, err
	}
	return Send(client, label, token, req)
}

// DoHTTPJSON sends a JSON HTTP request and decodes the JSON response into out.
func DoHTTPJSON[T any](ctx context.Context, client *http.Client, label, method, fullURL, token string, reqBody any) (*T, error) {
	req, err := newJSONRequest(ctx, method, fullURL, reqBody)
	if err != nil {
		return nil, err
	}
	return SendJSON[T](client, label, token, req)
}

func newJSONRequest(ctx context.Context, method, fullURL string, reqBody any) (*http.Request, error) {
	if reqBody == nil {
		return http.NewRequestWithContext(ctx, method, fullURL, nil)
	}
	b, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

// Send adds optional bearer auth to req, sends it, and checks for 2xx.
func Send(client *http.Client, label, token string, req *http.Request) (*http.Response, error) {
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s %s: %w", label, req.Method, req.URL, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return nil, &StatusError{Code: resp.StatusCode, msg: fmt.Sprintf("%s %s %s: status %d: %s", label, req.Method, req.URL, resp.StatusCode, bytes.TrimSpace(msg))}
	}
	return resp, nil
}

// StatusError is a peer's non-2xx answer.
type StatusError struct {
	Code int
	msg  string
}

func (e *StatusError) Error() string { return e.msg }

// SendJSON is Send followed by decoding the JSON response into a T.
func SendJSON[T any](client *http.Client, label, token string, req *http.Request) (*T, error) {
	resp, err := Send(client, label, token, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out T
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode response from %s %s: %w", label, req.URL, err)
	}
	return &out, nil
}

// WriteFileAtomic writes to a temp file in the target directory, fsyncs, and renames atomically.
func WriteFileAtomic(path string, write func(io.Writer) error) (retErr error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		if retErr != nil {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := write(tmp); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// IsUnreachable reports whether a DoHTTP error means no answer at all
// (refused, timed out, no route) rather than the peer answering with an error.
func IsUnreachable(err error) bool {
	var ue *url.Error
	return errors.As(err, &ue) && !errors.Is(err, context.Canceled)
}
