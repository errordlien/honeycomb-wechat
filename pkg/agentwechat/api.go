package agentwechat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// maxJSON bounds what one JSON answer or event may take in memory.
const maxJSON = 16 << 20

// apiError is an answer in which the daemon said no.
type apiError struct {
	Status int
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

func (e *apiError) Error() string {
	msg := fmt.Sprintf("agent-wechat said %d %s", e.Status, e.Code)
	if e.Reason != "" {
		msg += " (" + e.Reason + ")"
	}
	return msg
}

func hasCode(err error, codes ...string) bool {
	var api *apiError
	if !errors.As(err, &api) {
		return false
	}
	for _, code := range codes {
		if api.Code == code {
			return true
		}
	}
	return false
}

func isStatus(err error, status int) bool {
	var api *apiError
	return errors.As(err, &api) && api.Status == status
}

// refused reports whether the daemon turned a request down before acting on it.
func refused(err error) bool {
	var api *apiError
	return errors.As(err, &api) && api.Status >= 400 && api.Status < 500 && api.Status != http.StatusRequestTimeout
}

// api talks to one daemon.
type api struct {
	base  string
	token string
	http  *http.Client
}

func newAPI(base, token string) *api {
	// The daemon is on this machine, so a proxy must never see the token.
	return &api{base: base, token: token, http: &http.Client{Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 8}}}
}

// path joins escaped segments under /v1.
func path(segments ...string) string {
	var b strings.Builder
	b.WriteString("/v1")
	for _, s := range segments {
		b.WriteByte('/')
		b.WriteString(url.PathEscape(s))
	}
	return b.String()
}

type request struct {
	method string
	path   string
	query  url.Values
	// body is sent as JSON, unless raw is set.
	body        any
	raw         io.Reader
	contentType string
	// key makes a repeat of the same request harmless.
	key    string
	accept string
}

// do returns the answer to a request that succeeded. The caller closes it.
func (a *api) do(ctx context.Context, r request) (*http.Response, error) {
	body, contentType := r.raw, r.contentType
	if r.body != nil {
		data, err := json.Marshal(r.body)
		if err != nil {
			return nil, err
		}
		body, contentType = bytes.NewReader(data), "application/json"
	}
	address := a.base + r.path
	if len(r.query) > 0 {
		address += "?" + r.query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, r.method, address, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	for name, value := range map[string]string{"Content-Type": contentType, "Idempotency-Key": r.key, "Accept": r.accept} {
		if value != "" {
			req.Header.Set(name, value)
		}
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 300 {
		return resp, nil
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var out struct {
		Error apiError `json:"error"`
	}
	_ = json.Unmarshal(data, &out)
	out.Error.Status = resp.StatusCode
	if out.Error.Code == "" {
		out.Error.Code = "unknown_error"
	}
	return nil, &out.Error
}

// call is do for a JSON answer. It gives up after half a minute, which is
// plenty: anything slow is an operation or a job that is polled.
func (a *api) call(ctx context.Context, r request, into any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := a.do(ctx, r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxJSON))
	if err != nil || into == nil {
		return err
	}
	if err = json.Unmarshal(data, into); err != nil {
		return fmt.Errorf("agent-wechat's answer to %s makes no sense: %w", r.path, err)
	}
	return nil
}

func (a *api) get(ctx context.Context, path string, query url.Values, into any) error {
	return a.call(ctx, request{method: http.MethodGet, path: path, query: query}, into)
}

func (a *api) post(ctx context.Context, path, key string, body, into any) error {
	return a.call(ctx, request{method: http.MethodPost, path: path, key: key, body: body}, into)
}

// bytes reads a file of at most limit bytes.
func (a *api) bytes(ctx context.Context, path string, query url.Values, limit int64) ([]byte, http.Header, error) {
	resp, err := a.do(ctx, request{method: http.MethodGet, path: path, query: query})
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, nil, err
	} else if int64(len(data)) > limit {
		return nil, nil, fmt.Errorf("the file is larger than %d MB", limit>>20)
	}
	return data, resp.Header, nil
}

type accountInfo struct {
	ID            string  `json:"id"`
	Alias         *string `json:"alias"`
	Authenticated bool    `json:"authenticated"`
	Connection    string  `json:"connection"`
	OwnUsername   string  `json:"ownUsername"`
}

// operation is slow work on an account, such as a login.
type operation struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Result struct {
		Code         string `json:"code"`
		Reason       string `json:"reason"`
		QRAvailable  bool   `json:"qrAvailable"`
		QRGeneration int    `json:"qrGeneration"`
	} `json:"result"`
}

func (o *operation) why() string {
	if o.Result.Code != "" {
		return o.Result.Code
	} else if o.Result.Reason != "" {
		return o.Result.Reason
	}
	return o.State
}

type event struct {
	Cursor string          `json:"cursor"`
	Kind   string          `json:"kind"`
	Data   json.RawMessage `json:"data"`
}

// newestCursor is the point in the event log to follow from when the past
// doesn't matter.
func (a *api) newestCursor(ctx context.Context, account string) (string, error) {
	var page struct {
		NextCursor string `json:"nextCursor"`
	}
	err := a.get(ctx, path("accounts", account, "events"), url.Values{"newest": {"true"}, "limit": {"1"}}, &page)
	return page.NextCursor, err
}

// stream calls handle for every event after a cursor, until it fails or the
// connection drops.
func (a *api) stream(ctx context.Context, account, after string, handle func(*event) error) error {
	resp, err := a.do(ctx, request{
		method: http.MethodGet, path: path("accounts", account, "events", "stream"),
		query: url.Values{"after": {after}}, accept: "text/event-stream",
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(nil, maxJSON)
	var data []byte
	var kind, id string
	for lines.Scan() {
		line := lines.Text()
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch {
		case field == "data":
			if data != nil {
				data = append(data, '\n')
			}
			data = append(data, value...)
		case field == "id":
			id = value
		case field == "event":
			kind = value
		case line == "" && data != nil:
			if kind == "error" {
				var out struct {
					Error apiError `json:"error"`
				}
				_ = json.Unmarshal(data, &out)
				return &out.Error
			}
			evt := new(event)
			if err = json.Unmarshal(data, evt); err != nil {
				// It would be just as unreadable the next time, so go past it.
				evt = &event{Cursor: id, Kind: "unreadable", Data: json.RawMessage("{}")}
			}
			if err = handle(evt); err != nil {
				return err
			}
			data, kind = nil, ""
		}
	}
	if err = lines.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

// each goes through every page of a list until visit returns false.
func each[T any](ctx context.Context, a *api, path string, query url.Values, visit func(*T) bool) error {
	if query == nil {
		query = url.Values{}
	}
	query.Set("limit", "200")
	seen := make(map[string]bool)
	for {
		var page struct {
			Items      []json.RawMessage `json:"items"`
			NextCursor string            `json:"nextCursor"`
		}
		if err := a.get(ctx, path, query, &page); err != nil {
			return err
		}
		for _, raw := range page.Items {
			var gone struct {
				Deleted bool `json:"deleted"`
			}
			if json.Unmarshal(raw, &gone) == nil && gone.Deleted {
				continue
			}
			item := new(T)
			if err := json.Unmarshal(raw, item); err != nil {
				return fmt.Errorf("agent-wechat's list %s makes no sense: %w", path, err)
			} else if !visit(item) {
				return nil
			}
		}
		if page.NextCursor == "" {
			return nil
		} else if seen[page.NextCursor] {
			return fmt.Errorf("agent-wechat's list %s never ends", path)
		}
		seen[page.NextCursor] = true
		query.Set("cursor", page.NextCursor)
	}
}

// wait sleeps, unless ctx ends first.
func wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
