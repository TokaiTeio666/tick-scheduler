package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/TokaiTeio666/tick-scheduler/internal/domain"
)

func validCronRequest() createScheduleRequest {
	return createScheduleRequest{
		Name:     "daily-report",
		Kind:     "cron",
		Timezone: "Asia/Shanghai",
		CronExpr: "0 9 * * *",
		Callback: callbackSpec{URL: "http://127.0.0.1:18080/ok"},
	}
}

func TestBuildCreateInputCronDefaults(t *testing.T) {
	req := validCronRequest()
	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	in, err := buildCreateInput(&req, now)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if in.CallbackMethod != http.MethodPost {
		t.Errorf("method default = %q, want POST", in.CallbackMethod)
	}
	if in.TimeoutMS != 30000 || in.MaxAttempts != 3 || in.BackoffBaseMS != 1000 || in.BackoffMaxMS != 60000 {
		t.Errorf("unexpected defaults: %+v", in)
	}
	wantNext := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC) // 09:00 Asia/Shanghai
	if !in.NextRunAt.Equal(wantNext) {
		t.Errorf("NextRunAt = %s, want %s", in.NextRunAt, wantNext)
	}
	if in.RunAt != nil {
		t.Errorf("RunAt should be nil for cron")
	}
}

func TestBuildCreateInputOnce(t *testing.T) {
	runAt := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	timeout := 1234
	attempts := 5
	base, max := int64(50), int64(500)
	req := createScheduleRequest{
		Name:        "one-shot",
		Kind:        "once",
		Timezone:    "UTC",
		RunAt:       &runAt,
		Callback:    callbackSpec{Method: "put", URL: "https://example.com/hook", Headers: map[string]string{"A": "b"}, Body: json.RawMessage(`{"x":1}`)},
		TimeoutMS:   &timeout,
		MaxAttempts: &attempts,
		Backoff:     &backoffSpec{BaseMS: &base, MaxMS: &max},
	}
	in, err := buildCreateInput(&req, time.Now())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if in.Kind != domain.KindOnce || in.RunAt == nil || !in.RunAt.Equal(runAt) || !in.NextRunAt.Equal(runAt) {
		t.Errorf("once schedule times wrong: %+v", in)
	}
	if in.CallbackMethod != "PUT" || in.TimeoutMS != 1234 || in.MaxAttempts != 5 || in.BackoffBaseMS != 50 || in.BackoffMaxMS != 500 {
		t.Errorf("fields not applied: %+v", in)
	}
	if string(in.CallbackBody) != `{"x":1}` {
		t.Errorf("body = %s", in.CallbackBody)
	}
}

func TestBuildCreateInputValidation(t *testing.T) {
	runAt := time.Now().Add(time.Hour)
	neg := -1
	badBackoffMax := int64(10)
	base := int64(100)
	cases := []struct {
		name    string
		mutate  func(r *createScheduleRequest)
		wantErr string
	}{
		{"missing name", func(r *createScheduleRequest) { r.Name = "  " }, "name"},
		{"bad kind", func(r *createScheduleRequest) { r.Kind = "weekly" }, "kind"},
		{"cron without expr", func(r *createScheduleRequest) { r.CronExpr = "" }, "cron_expr"},
		{"cron with run_at", func(r *createScheduleRequest) { r.RunAt = &runAt }, "run_at"},
		{"bad cron expr", func(r *createScheduleRequest) { r.CronExpr = "99 * * * *" }, "cron"},
		{"bad timezone", func(r *createScheduleRequest) { r.Timezone = "Mars/Olympus" }, "timezone"},
		{"bad url", func(r *createScheduleRequest) { r.Callback.URL = "ftp://example.com/x" }, "callback.url"},
		{"relative url", func(r *createScheduleRequest) { r.Callback.URL = "/relative" }, "callback.url"},
		{"bad method", func(r *createScheduleRequest) { r.Callback.Method = "TRACE" }, "callback.method"},
		{"negative timeout", func(r *createScheduleRequest) { r.TimeoutMS = &neg }, "timeout_ms"},
		{"zero attempts", func(r *createScheduleRequest) { r.MaxAttempts = &neg }, "max_attempts"},
		{"max < base", func(r *createScheduleRequest) { r.Backoff = &backoffSpec{BaseMS: &base, MaxMS: &badBackoffMax} }, "backoff"},
		{"once without run_at", func(r *createScheduleRequest) { r.Kind = "once"; r.CronExpr = "" }, "run_at"},
		{"once with cron_expr", func(r *createScheduleRequest) { r.Kind = "once"; r.RunAt = &runAt }, "cron_expr"},
	}
	for _, tc := range cases {
		req := validCronRequest()
		tc.mutate(&req)
		_, err := buildCreateInput(&req, time.Now())
		if err == nil {
			t.Errorf("%s: expected error", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: error %q does not mention %q", tc.name, err.Error(), tc.wantErr)
		}
	}
}

func TestBuildCreateInputRejectsInvalidBody(t *testing.T) {
	req := validCronRequest()
	req.Callback.Body = json.RawMessage(`{"broken"`)
	if _, err := buildCreateInput(&req, time.Now()); err == nil {
		t.Fatal("expected invalid JSON body to be rejected")
	}
}
