package memoryadmin

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type fakeWriter struct {
	writes  int
	forgets int
	err     error
}

func (f *fakeWriter) Write(userID, key string, body []byte, reason string, ttl time.Duration) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	f.writes++
	return "digest-1", nil
}

func (f *fakeWriter) Forget(userID, reason string, keys []string) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	f.forgets += len(keys)
	return len(keys), nil
}

func TestWriteRequiresReason(t *testing.T) {
	w := &fakeWriter{}
	h := Handler(w)
	req := httptest.NewRequest(http.MethodPost, "/memory/write", strings.NewReader(`{"user_id":"u1","key":"k","body":"b"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || w.writes != 0 {
		t.Fatalf("缺理由应 400 且不写库，实得 %d/%d", rec.Code, w.writes)
	}
}

func TestWriteOK(t *testing.T) {
	w := &fakeWriter{}
	h := Handler(w)
	req := httptest.NewRequest(http.MethodPost, "/memory/write", strings.NewReader(`{"user_id":"u1","key":"k","body":"b","ttl_ms":1000}`))
	req.Header.Set("X-Memory-Reason", "lesson")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || w.writes != 1 || !strings.Contains(rec.Body.String(), "digest-1") {
		t.Fatalf("应写入并回摘要，实得 %d %s", rec.Code, rec.Body.String())
	}
}

func TestWriteErrorIsNot200(t *testing.T) {
	w := &fakeWriter{err: errors.New("AUDIT_DEGRADED")}
	h := Handler(w)
	req := httptest.NewRequest(http.MethodPost, "/memory/write", strings.NewReader(`{"user_id":"u1","key":"k","body":"b"}`))
	req.Header.Set("X-Memory-Reason", "lesson")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("后端失败不能回 200，实得 %d", rec.Code)
	}
}

func TestOnlyPost(t *testing.T) {
	h := Handler(&fakeWriter{})
	req := httptest.NewRequest(http.MethodGet, "/memory/write", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("非 POST 应 405，实得 %d", rec.Code)
	}
}
