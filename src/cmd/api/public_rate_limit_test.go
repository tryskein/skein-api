package main

// public_rate_limit_test.go — row 19: the RateLimit headers of the product
// server, built from config.Load with a request limit of N per key: exact
// values in the order the requests of a key were counted, the 429 of the
// request limit and of failed authentications, keys of one owner counted
// apart, and the remaining counts of concurrent requests of one key.

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
)

// rateLimitN is the request limit per key of this test's server.
const rateLimitN = 12

// limitHeaders reads the three RateLimit headers of an answer; present
// reports whether any of them is there.
func limitHeaders(t *testing.T, h http.Header) (limit, remaining, reset int, present bool) {
	t.Helper()
	read := func(name string) int {
		v := h.Get(name)
		if v == "" {
			return -1
		}
		present = true
		n, err := strconv.Atoi(v)
		if err != nil {
			t.Fatalf("%s %q is not an integer", name, v)
		}
		return n
	}
	return read("RateLimit-Limit"), read("RateLimit-Remaining"), read("RateLimit-Reset"), present
}

func TestPublicRateLimit_Headers(t *testing.T) {
	t.Setenv("SKEIN_PUBLIC_API_RATE_LIMIT_PER_MINUTE", strconv.Itoa(rateLimitN))
	t.Setenv("SKEIN_PUBLIC_API_AUTH_FAILURES_PER_MINUTE", "2")
	w := newClassWorld(t)
	keyA := w.key(w.owner, levelKey(apikeys.LevelRead))
	keyB := w.key(w.owner, levelKey(apikeys.LevelRead))
	keyC := w.key(w.owner, levelKey(apikeys.LevelRead))
	read := opCall{http.MethodGet, "/api/v1/projects/" + w.p.String(), nil, nil}

	t.Run("the requests of one key in the order counted", func(t *testing.T) {
		w.t = t
		lastReset := 61
		for i := 1; i <= rateLimitN; i++ {
			a := w.do(keyA, read, "", nil)
			if a.status != http.StatusOK {
				t.Fatalf("request %d: %d %s", i, a.status, a.body)
			}
			limit, remaining, reset, _ := limitHeaders(t, a.header)
			if limit != rateLimitN || remaining != rateLimitN-i {
				t.Errorf("request %d: RateLimit-Limit %d, RateLimit-Remaining %d; want %d and %d", i, limit, remaining, rateLimitN, rateLimitN-i)
			}
			if reset < 1 || reset > 60 || reset > lastReset {
				t.Errorf("request %d: RateLimit-Reset %d, want 1..60 and not above the earlier %d", i, reset, lastReset)
			}
			lastReset = reset
		}
		a := w.do(keyA, read, "", nil)
		if a.status != http.StatusTooManyRequests {
			t.Fatalf("request %d: %d %s, want 429", rateLimitN+1, a.status, a.body)
		}
		limit, remaining, reset, _ := limitHeaders(t, a.header)
		if limit != rateLimitN || remaining != 0 {
			t.Errorf("the 429: RateLimit-Limit %d, RateLimit-Remaining %d; want %d and 0", limit, remaining, rateLimitN)
		}
		if retry := a.header.Get("Retry-After"); retry != strconv.Itoa(reset) || reset < 1 || reset > 60 {
			t.Errorf("the 429: RateLimit-Reset %d, Retry-After %q; want equal, within 1..60", reset, retry)
		}
		body := a.object(t)
		if body["code"] != "rate_limited" || body["limit"] != "requests" {
			t.Errorf("the 429: code %v, limit %v; want rate_limited and requests", body["code"], body["limit"])
		}
		if id := a.header.Get("X-Request-Id"); id == "" || body["requestId"] != id {
			t.Errorf("the 429: requestId %v, X-Request-Id %q", body["requestId"], id)
		}
	})

	t.Run("another key of the same owner counts from the limit", func(t *testing.T) {
		w.t = t
		a := w.do(keyB, read, "", nil)
		if a.status != http.StatusOK {
			t.Fatalf("%d %s", a.status, a.body)
		}
		if limit, remaining, _, _ := limitHeaders(t, a.header); limit != rateLimitN || remaining != rateLimitN-1 {
			t.Errorf("RateLimit-Limit %d, RateLimit-Remaining %d; want %d and %d", limit, remaining, rateLimitN, rateLimitN-1)
		}
	})

	t.Run("concurrent requests of one key", func(t *testing.T) {
		const k = 6
		got := make([]int, k)
		var wg sync.WaitGroup
		for i := range k {
			wg.Add(1)
			go func() {
				defer wg.Done()
				req := httptest.NewRequest(read.method, read.path, nil)
				req.Header.Set(auth.HeaderAPIKey, keyC)
				rec := httptest.NewRecorder()
				w.h.ServeHTTP(rec, req)
				got[i] = -1
				if rec.Code == http.StatusOK {
					if n, err := strconv.Atoi(rec.Result().Header.Get("RateLimit-Remaining")); err == nil {
						got[i] = n
					}
				}
			}()
		}
		wg.Wait()
		slices.Sort(got)
		want := make([]int, k)
		for i := range k {
			want[i] = rateLimitN - k + i
		}
		if !slices.Equal(got, want) {
			t.Errorf("RateLimit-Remaining of %d concurrent requests %v, want %v", k, got, want)
		}
	})

	t.Run("failed authentications", func(t *testing.T) {
		w.t = t
		bad := "ska_" + w.sfx + "notakeynotakeynotakeynotakeynota"
		for i := 1; i <= 2; i++ {
			a := w.do(bad, read, "", nil)
			if a.status != http.StatusUnauthorized {
				t.Fatalf("failure %d: %d %s", i, a.status, a.body)
			}
			if _, _, _, present := limitHeaders(t, a.header); present {
				t.Errorf("the 401 carries RateLimit headers: %v", a.header)
			}
		}
		a := w.do(bad, read, "", nil)
		if a.status != http.StatusTooManyRequests {
			t.Fatalf("over the failure limit: %d %s, want 429", a.status, a.body)
		}
		if body := a.object(t); body["limit"] != "auth_failures" {
			t.Errorf("limit %v, want auth_failures", body["limit"])
		}
		if _, _, _, present := limitHeaders(t, a.header); present {
			t.Errorf("the 429 of failed authentications carries RateLimit headers: %v", a.header)
		}
	})
}
