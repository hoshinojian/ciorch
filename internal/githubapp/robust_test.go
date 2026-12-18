package githubapp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func zeroSleep(c *Client) {
	c.sleep = func(ctx context.Context, d time.Duration) error { return nil }
}

// §3.4.3/§8.1：5xx 同轮退避重试 2 次（注入零等待）。
func TestRetryOn5xx(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) <= 2 {
			w.WriteHeader(503)
			return
		}
		writeTestResponse(t, w, []byte(`{"total_count":0,"workflow_runs":[]}`))
	}))
	defer srv.Close()
	c := NewClient("TESTTOKEN123456", WithBaseURL(srv.URL), WithRetryBackoff(0, 0))
	zeroSleep(c)
	if _, err := c.ListRuns(context.Background(), "a/b", time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("两次 503 后第三次应成功: %v", err)
	}
	if atomic.LoadInt32(&calls) != 3 {
		t.Fatalf("应共调用 3 次，got %d", calls)
	}
}

// 4xx 不重试。
func TestNoRetryOn4xx(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(404)
	}))
	defer srv.Close()
	c := NewClient("TESTTOKEN123456", WithBaseURL(srv.URL), WithRetryBackoff(0, 0))
	zeroSleep(c)
	if _, err := c.ListRuns(context.Background(), "a/b", time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)); err == nil {
		t.Fatal("404 应报错")
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("4xx 不应重试，got %d 次", calls)
	}
}

// ETag 缓存并发安全：daemon 每仓一个 goroutine 共用一个 Client，etags map
// 被并发读写（裸 map 会 fatal error 崩进程；-race 下必报）。多仓托管才暴露。
func TestETagCacheConcurrentRepos(t *testing.T) {
	var n int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", fmt.Sprintf(`"%d"`, atomic.AddInt64(&n, 1)))
		writeTestResponse(t, w, []byte(`{"total_count":0,"runners":[]}`))
	}))
	defer srv.Close()
	c := NewClient("TESTTOKEN123456", WithBaseURL(srv.URL), WithRetryBackoff(0, 0))
	zeroSleep(c)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if _, err := c.ListRunners(context.Background(), fmt.Sprintf("o/r%d-%d", g, i%3)); err != nil {
					t.Error(err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

// ETag 条件请求：304 直接用缓存 body（§8.1）。
func TestETag304UsesCache(t *testing.T) {
	var calls int32
	var sawConditional bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("ETag", `"abc"`)
			writeTestResponse(t, w, []byte(`{"total_count":1,"workflow_runs":[{"id":7,"created_at":"2026-11-20T11:00:00Z"}]}`))
			return
		}
		if r.Header.Get("If-None-Match") == `"abc"` {
			sawConditional = true
			w.WriteHeader(304) // not modified
			return
		}
		writeTestResponse(t, w, []byte(`{"total_count":9}`))
	}))
	defer srv.Close()
	c := NewClient("TESTTOKEN123456", WithBaseURL(srv.URL))
	zeroSleep(c)
	runs, err := c.ListRuns(context.Background(), "a/b", time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC))
	if err != nil || len(runs) != 1 {
		t.Fatalf("首次: runs=%v err=%v", runs, err)
	}
	runs2, err := c.ListRuns(context.Background(), "a/b", time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC))
	if err != nil || len(runs2) != 1 || runs2[0].ID != 7 {
		t.Fatalf("304 应用缓存: runs=%v err=%v", runs2, err)
	}
	if !sawConditional {
		t.Fatal("第二次请求应带 If-None-Match")
	}
	if atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("应共 2 次请求，got %d", calls)
	}
}

// 429 带 Retry-After：遵守（注入 sleeper 记录等待）后重试成功。
func Test429RetryAfter(t *testing.T) {
	var calls int32
	var slept []time.Duration
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(429)
			return
		}
		writeTestResponse(t, w, []byte(`{"runners":[]}`))
	}))
	defer srv.Close()
	c := NewClient("TESTTOKEN123456", WithBaseURL(srv.URL), WithRetryBackoff(0))
	c.sleep = func(ctx context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}
	if _, err := c.ListRunners(context.Background(), "a/b"); err != nil {
		t.Fatalf("429 后应重试成功: %v", err)
	}
	if len(slept) == 0 || slept[0] != 2*time.Second {
		t.Fatalf("应遵守 Retry-After=2s，slept=%v", slept)
	}
}

// RateRemaining 暴露给 daemon 做 <10% 时轮询 ×4。
func TestRateRemainingExposed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "42")
		writeTestResponse(t, w, []byte(`{"runners":[]}`))
	}))
	defer srv.Close()
	c := NewClient("TESTTOKEN123456", WithBaseURL(srv.URL))
	if _, err := c.ListRunners(context.Background(), "a/b"); err != nil {
		t.Fatal(err)
	}
	if c.RateRemaining() != 42 {
		t.Fatalf("应读到 42，got %d", c.RateRemaining())
	}
}

// shadow 实录回归（2026-11-20）：runners API 的 labels 是对象数组
// （{"id","name"}），按 []string 解析会在一有 runner 注册时炸掉 runners 路。
func TestListRunnersLabelsAreObjects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestResponse(t, w, []byte(`{"runners":[{"id":42,"name":"ci-nms-team2-ci-sgp1-01","status":"online","busy":false,"labels":[{"id":1,"name":"self-hosted"},{"id":2,"name":"ci"}]}]}`))
	}))
	defer srv.Close()
	c := NewClient("TESTTOKEN123456", WithBaseURL(srv.URL))
	rs, err := c.ListRunners(context.Background(), "a/b")
	if err != nil {
		t.Fatalf("对象 labels 必须可解析: %v", err)
	}
	names := rs[0].LabelNames()
	if len(names) != 2 || names[0] != "self-hosted" || names[1] != "ci" {
		t.Fatalf("label 名解析不对: %v", names)
	}
}

// 用量统计（V3 推法的数据源）：请求数/304 数/Remaining 首尾；Swap 清零。
func TestUsageStats(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		w.Header().Set("X-RateLimit-Remaining", fmt.Sprintf("%d", 100-int(n)))
		if n == 2 {
			w.Header().Set("ETag", `"v1"`)
		}
		if n >= 3 && r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(304)
			return
		}
		writeTestResponse(t, w, []byte(`{"runners":[]}`))
	}))
	defer srv.Close()
	c := NewClient("TESTTOKEN123456", WithBaseURL(srv.URL))
	zeroSleep(c)
	// 三次请求：2 次正常 + 1 次 304（第二次存了 ETag）
	for i := 0; i < 2; i++ {
		if _, err := c.ListRunners(context.Background(), "a/b"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.ListRunners(context.Background(), "a/b"); err != nil {
		t.Fatal(err)
	}
	u := c.Usage()
	if u.Requests != 3 {
		t.Fatalf("应记 3 次请求，got %d", u.Requests)
	}
	if u.NotModified != 1 {
		t.Fatalf("应记 1 次 304，got %d", u.NotModified)
	}
	if u.RemainingStart != 99 || u.RemainingEnd != 97 {
		t.Fatalf("Remaining 首尾不对: %+v", u)
	}
	// Swap 清零
	u2 := c.SwapUsage()
	if u2.Requests != 3 || u2.NotModified != 1 {
		t.Fatalf("Swap 应返回统计: %+v", u2)
	}
	if u3 := c.Usage(); u3.Requests != 0 || u3.NotModified != 0 || u3.RemainingStart != -1 {
		t.Fatalf("Swap 后应清零: %+v", u3)
	}
}

func TestETagBoundAndInvalidation(t *testing.T) {
	var conditional atomic.Int32
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" {
			conditional.Add(1)
		}
		if r.URL.Path != "/changed" || calls.Add(1) == 1 {
			w.Header().Set("ETag", `"v1"`)
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer srv.Close()
	c := NewClient("test", WithBaseURL(srv.URL))
	get := func(path string) {
		t.Helper()
		if _, _, err := c.fetch(t.Context(), "o/r", path, ""); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		get("changed")
	}
	if conditional.Load() != 1 {
		t.Errorf("未带 ETag 的新响应应使旧缓存失效: %d", conditional.Load())
	}
	for i := 0; i < 257; i++ {
		get(fmt.Sprintf("page/%d", i))
		if i == 255 {
			get("page/0")
		}
	}
	before := conditional.Load()
	get("page/0")
	get("page/1")
	if conditional.Load()-before != 1 {
		t.Error("缓存应保留最近访问的项，并淘汰最久未用页面")
	}
}

func TestUnexpected304FailsClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(304) }))
	defer srv.Close()
	c := NewClient("test", WithBaseURL(srv.URL))
	zeroSleep(c)
	if _, _, err := c.fetch(t.Context(), "o/r", "runners", ""); err == nil {
		t.Fatal("无缓存的 304 不是一次成功观察")
	}
}

func TestETagCacheAccountsForBackingArrays(t *testing.T) {
	var cache etagCache
	cache.put(etagEntry{url: "old", etag: "a", body: make([]byte, 1, maxETagBytes-100)})
	cache.put(etagEntry{url: "new", etag: "b", body: make([]byte, 200)})
	if cache.get("old").etag != "" || cache.get("new").etag != "b" {
		t.Fatal("缓存应按驻留字节淘汰")
	}
	cache.put(etagEntry{url: "new"})
	if cache.bytes != 0 || cache.recent.Len() != 0 {
		t.Fatal("移除时应释放计数")
	}
}

func TestLowQuotaByRepoAndReset(t *testing.T) {
	now := time.Unix(1000, 0)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remaining := "99"
		if r.URL.Path == "/repos/a/two/actions/runners" {
			remaining = "100"
		}
		w.Header().Set("X-RateLimit-Remaining", remaining)
		w.Header().Set("X-RateLimit-Limit", "1000")
		w.Header().Set("X-RateLimit-Reset", "1060")
		writeTestResponse(t, w, []byte("{\"runners\":[]}"))
	}))
	defer srv.Close()
	c := NewClient("placeholder", WithBaseURL(srv.URL))
	for _, repo := range []string{"a/one", "a/two"} {
		if _, err := c.ListRunners(t.Context(), repo); err != nil {
			t.Fatal(err)
		}
	}
	if !c.LowQuota("a/one", now) || c.LowQuota("a/two", now) || c.LowQuota("a/one", now.Add(time.Minute)) || c.LowQuota("a/unknown", now) {
		t.Fatal("低余量条件需按仓隔离，严格小于 10%，重置后失效")
	}
}
