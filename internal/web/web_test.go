package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kurerere/ser2net/internal/bridge"
	"github.com/kurerere/ser2net/internal/serial"
)

type fakeController struct {
	status       bridge.Status
	cfgCalls     []serial.Config
	autoCalls    int
	enabledCalls []bool
	cfgErr       error
	autoErr      error
	enabledErr   error
}

func (f *fakeController) Status() bridge.Status { return f.status }

func (f *fakeController) SetConfig(ctx context.Context, cfg serial.Config) error {
	f.cfgCalls = append(f.cfgCalls, cfg)
	if f.cfgErr != nil {
		return f.cfgErr
	}
	f.status.Mode = "manual"
	f.status.Config = cfg.String()
	f.status.Locked = false
	return nil
}

func (f *fakeController) SetAuto(ctx context.Context) error {
	f.autoCalls++
	if f.autoErr != nil {
		return f.autoErr
	}
	f.status.Mode = "auto"
	f.status.Locked = false
	return nil
}

func (f *fakeController) SetEnabled(ctx context.Context, enabled bool) error {
	f.enabledCalls = append(f.enabledCalls, enabled)
	if f.enabledErr != nil {
		return f.enabledErr
	}
	f.status.Enabled = enabled
	if !enabled {
		f.status.Connected = false
		f.status.Clients = []bridge.ClientInfo{}
	}
	return nil
}

func doRequest(t *testing.T, h http.Handler, method, target, body, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, target, nil)
	} else {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func requireJSON(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type = %q", got)
	}
}

func decodeError(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var resp errorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode error response %q: %v", rec.Body.String(), err)
	}
	if resp.Error == "" {
		t.Fatalf("empty error response: %s", rec.Body.String())
	}
	return resp.Error
}

func TestIndex(t *testing.T) {
	rec := doRequest(t, Handler(&fakeController{}), http.MethodGet, "/", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("Cache-Control = %q", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", got)
	}
	body := rec.Body.String()
	for _, want := range []string{"<title>ser2net</title>", "应用", "自动探测", "客户端连接", "总开关"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q", want)
		}
	}
	if strings.Contains(body, "://") {
		t.Error("index.html references external resources")
	}
}

func TestStatus(t *testing.T) {
	connected := time.Date(2026, time.December, 15, 8, 30, 0, 0, time.UTC)
	want := bridge.Status{
		Enabled:   true,
		Device:    "/dev/ttyUSB0",
		Connected: true,
		Mode:      "manual",
		Config:    "115200:8N1",
		Locked:    false,
		Clients: []bridge.ClientInfo{
			{Address: "192.168.1.10", Port: 50001, ConnectedAt: connected},
			{Address: "192.168.1.11", Port: 50002, ConnectedAt: connected.Add(time.Second)},
		},
	}
	rec := doRequest(t, Handler(&fakeController{status: want}), http.MethodGet, "/api/status", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	requireJSON(t, rec)
	var got bridge.Status
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("status = %+v, want %+v", got, want)
	}
	var raw struct {
		Enabled *bool                        `json:"enabled"`
		Clients []map[string]json.RawMessage `json:"clients"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode raw status: %v", err)
	}
	if raw.Enabled == nil || !*raw.Enabled {
		t.Errorf("enabled missing or false: %s", rec.Body.String())
	}
	if len(raw.Clients) != len(want.Clients) {
		t.Fatalf("clients array length = %d, want %d", len(raw.Clients), len(want.Clients))
	}
	for i, entry := range raw.Clients {
		for _, key := range []string{"address", "port", "connected_at"} {
			if _, ok := entry[key]; !ok {
				t.Errorf("clients[%d] missing %q: %s", i, key, rec.Body.String())
			}
		}
	}
}

func TestStatusEncodesEmptyClientsAsArray(t *testing.T) {
	status := bridge.Status{
		Device:    "/dev/ttyUSB0",
		Connected: false,
		Mode:      "auto",
		Config:    "115200:8N1",
		Clients:   []bridge.ClientInfo{},
	}
	rec := doRequest(t, Handler(&fakeController{status: status}), http.MethodGet, "/api/status", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	requireJSON(t, rec)
	var raw struct {
		Clients json.RawMessage `json:"clients"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if got := string(raw.Clients); got != "[]" {
		t.Fatalf("clients JSON = %s, want []", got)
	}
}

func TestSetConfig(t *testing.T) {
	initial := bridge.Status{
		Device:    "/dev/ttyUSB0",
		Connected: true,
		Mode:      "auto",
		Config:    "115200:8N1",
		Locked:    true,
		Clients: []bridge.ClientInfo{
			{Address: "127.0.0.1", Port: 41000, ConnectedAt: time.Date(2026, time.December, 15, 9, 0, 0, 0, time.UTC)},
		},
	}
	c := &fakeController{status: initial}
	rec := doRequest(t, Handler(c), http.MethodPost, "/api/config", `{"config":"9600:7E2"}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	requireJSON(t, rec)
	wantCfg := serial.Config{Baud: 9600, DataBits: 7, Parity: serial.ParityEven, StopBits: serial.Stop2}
	if len(c.cfgCalls) != 1 || c.cfgCalls[0] != wantCfg {
		t.Fatalf("SetConfig calls = %+v, want [%+v]", c.cfgCalls, wantCfg)
	}
	var got bridge.Status
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	want := initial
	want.Mode = "manual"
	want.Config = "9600:7E2"
	want.Locked = false
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("response status = %+v, want %+v", got, want)
	}
}

func TestConfigRejectsBadInput(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "unsupported baud", body: `{"config":"12345:8N1"}`},
		{name: "bad data bits", body: `{"config":"115200:9N1"}`},
		{name: "empty config", body: `{"config":""}`},
		{name: "invalid json", body: `{"config":`},
		{name: "trailing data", body: `{"config":"9600:8N1"} extra`},
		{name: "body too large", body: `{"config":"` + strings.Repeat("a", 5000) + `"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &fakeController{}
			rec := doRequest(t, Handler(c), http.MethodPost, "/api/config", tc.body, "application/json")
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
			}
			requireJSON(t, rec)
			_ = decodeError(t, rec)
			if len(c.cfgCalls) != 0 {
				t.Fatalf("SetConfig called %d times, want 0", len(c.cfgCalls))
			}
		})
	}
}

func TestSetAuto(t *testing.T) {
	initial := bridge.Status{
		Device:    "/dev/ttyUSB0",
		Connected: true,
		Mode:      "manual",
		Config:    "9600:8N1",
		Locked:    false,
		Clients: []bridge.ClientInfo{
			{Address: "127.0.0.1", Port: 41001, ConnectedAt: time.Date(2026, time.December, 15, 9, 5, 0, 0, time.UTC)},
		},
	}
	c := &fakeController{status: initial}
	rec := doRequest(t, Handler(c), http.MethodPost, "/api/auto", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	requireJSON(t, rec)
	if c.autoCalls != 1 {
		t.Fatalf("SetAuto calls = %d, want 1", c.autoCalls)
	}
	var got bridge.Status
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	want := initial
	want.Mode = "auto"
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("response status = %+v, want %+v", got, want)
	}
}

func TestSetEnabled(t *testing.T) {
	initial := bridge.Status{
		Enabled:   true,
		Device:    "/dev/ttyUSB0",
		Connected: true,
		Mode:      "manual",
		Config:    "115200:8N1",
		Clients: []bridge.ClientInfo{
			{Address: "127.0.0.1", Port: 41002, ConnectedAt: time.Date(2026, time.December, 15, 9, 10, 0, 0, time.UTC)},
		},
	}
	c := &fakeController{status: initial}
	rec := doRequest(t, Handler(c), http.MethodPost, "/api/enabled", `{"enabled":false}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	requireJSON(t, rec)
	if len(c.enabledCalls) != 1 || c.enabledCalls[0] != false {
		t.Fatalf("SetEnabled calls = %v, want [false]", c.enabledCalls)
	}
	var got bridge.Status
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if got.Enabled {
		t.Fatalf("response status enabled = true, want false")
	}
	if got.Connected || len(got.Clients) != 0 {
		t.Fatalf("response status still connected: %+v", got)
	}

	rec = doRequest(t, Handler(c), http.MethodPost, "/api/enabled", `{"enabled":true}`, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(c.enabledCalls) != 2 || c.enabledCalls[1] != true {
		t.Fatalf("SetEnabled calls = %v, want [false true]", c.enabledCalls)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !got.Enabled {
		t.Fatalf("response status enabled = false, want true")
	}
}

func TestEnabledRejectsBadInput(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "missing enabled", body: `{}`},
		{name: "null enabled", body: `{"enabled":null}`},
		{name: "wrong type", body: `{"enabled":"false"}`},
		{name: "invalid json", body: `{"enabled":`},
		{name: "trailing data", body: `{"enabled":true} extra`},
		{name: "body too large", body: `{"enabled":true,"pad":"` + strings.Repeat("a", 5000) + `"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &fakeController{}
			rec := doRequest(t, Handler(c), http.MethodPost, "/api/enabled", tc.body, "application/json")
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
			}
			requireJSON(t, rec)
			_ = decodeError(t, rec)
			if len(c.enabledCalls) != 0 {
				t.Fatalf("SetEnabled called %d times, want 0", len(c.enabledCalls))
			}
		})
	}
}

func TestControllerErrors(t *testing.T) {
	cases := []struct {
		name       string
		path       string
		body       string
		cfgErr     error
		autoErr    error
		enabledErr error
		wantCode   int
		wantErrMsg string
	}{
		{
			name:       "config error",
			path:       "/api/config",
			body:       `{"config":"115200:8N1"}`,
			cfgErr:     errors.New("apply failed"),
			wantCode:   http.StatusInternalServerError,
			wantErrMsg: "apply failed",
		},
		{
			name:       "config deadline",
			path:       "/api/config",
			body:       `{"config":"115200:8N1"}`,
			cfgErr:     context.DeadlineExceeded,
			wantCode:   http.StatusGatewayTimeout,
			wantErrMsg: context.DeadlineExceeded.Error(),
		},
		{
			name:       "auto error",
			path:       "/api/auto",
			autoErr:    errors.New("auto failed"),
			wantCode:   http.StatusInternalServerError,
			wantErrMsg: "auto failed",
		},
		{
			name:       "auto deadline",
			path:       "/api/auto",
			autoErr:    context.DeadlineExceeded,
			wantCode:   http.StatusGatewayTimeout,
			wantErrMsg: context.DeadlineExceeded.Error(),
		},
		{
			name:       "enabled error",
			path:       "/api/enabled",
			body:       `{"enabled":false}`,
			enabledErr: errors.New("switch failed"),
			wantCode:   http.StatusInternalServerError,
			wantErrMsg: "switch failed",
		},
		{
			name:       "enabled deadline",
			path:       "/api/enabled",
			body:       `{"enabled":false}`,
			enabledErr: context.DeadlineExceeded,
			wantCode:   http.StatusGatewayTimeout,
			wantErrMsg: context.DeadlineExceeded.Error(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &fakeController{cfgErr: tc.cfgErr, autoErr: tc.autoErr, enabledErr: tc.enabledErr}
			rec := doRequest(t, Handler(c), http.MethodPost, tc.path, tc.body, "application/json")
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantCode, rec.Body.String())
			}
			requireJSON(t, rec)
			if got := decodeError(t, rec); got != tc.wantErrMsg {
				t.Fatalf("error = %q, want %q", got, tc.wantErrMsg)
			}
		})
	}
}

func TestMethodNotAllowed(t *testing.T) {
	h := Handler(&fakeController{})
	cases := []struct{ method, target string }{
		{http.MethodGet, "/api/config"},
		{http.MethodGet, "/api/auto"},
		{http.MethodGet, "/api/enabled"},
		{http.MethodPost, "/api/status"},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.target, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d, want 405", tc.method, tc.target, rec.Code)
		}
	}
}
