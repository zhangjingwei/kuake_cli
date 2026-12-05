package sdk

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// 会话凭证轮换与续期的回归测试。
//
// 这些用例锁定三个行为：
//  1. 响应里的 Set-Cookie 只合并白名单字段，统计类字段不能被带进请求头；
//  2. 字段顺序稳定（Go 的 map 迭代随机，不排序会让同一客户端每次 Cookie 头都不同）；
//  3. RefreshPuus 必须**先剥掉 __puus 再请求** —— 带着旧值请求时服务端不会下发新值。

func newTestClient(t *testing.T, cookie string) *QuarkClient {
	t.Helper()
	qc := NewQuarkClient(cookie)
	qc.authCheckValid = true
	return qc
}

func TestMergeResponseCookiesKeepsTrackedFieldsOnly(t *testing.T) {
	qc := newTestClient(t, "__pus=PUS; __puus=OLD; ctoken=CT")
	resp := &http.Response{Header: http.Header{}}
	resp.Header.Add("Set-Cookie", "__puus=NEW; Path=/; HttpOnly")
	resp.Header.Add("Set-Cookie", "__itrace_wid=tracking; Path=/")

	if !qc.mergeResponseCookies(resp) {
		t.Fatal("expected merge to report a change for __puus")
	}

	snapshot := qc.CookieSnapshot()
	if snapshot["__puus"] != "NEW" {
		t.Errorf("__puus = %q, want NEW", snapshot["__puus"])
	}
	if snapshot["__pus"] != "PUS" {
		t.Errorf("__pus = %q, want unchanged PUS", snapshot["__pus"])
	}
	if _, exists := snapshot["__itrace_wid"]; exists {
		t.Error("tracking cookie must not be merged into the request cookie")
	}
}

func TestMergeResponseCookiesReportsNoChangeWhenValueIdentical(t *testing.T) {
	qc := newTestClient(t, "__pus=PUS; __puus=SAME")
	resp := &http.Response{Header: http.Header{}}
	resp.Header.Add("Set-Cookie", "__puus=SAME; Path=/")

	if qc.mergeResponseCookies(resp) {
		t.Error("identical value must not be reported as a change")
	}
}

func TestMergeResponseCookiesInvokesHandler(t *testing.T) {
	qc := newTestClient(t, "__pus=PUS; __puus=OLD")
	var got map[string]string
	var calls int
	qc.OnCookiesRotated = func(cookies map[string]string) {
		calls++
		got = cookies
	}

	resp := &http.Response{Header: http.Header{}}
	resp.Header.Add("Set-Cookie", "__puus=NEW; Path=/")
	qc.mergeResponseCookies(resp)

	if calls != 1 {
		t.Fatalf("handler called %d times, want 1", calls)
	}
	if got["__puus"] != "NEW" {
		t.Errorf("handler snapshot __puus = %q, want NEW", got["__puus"])
	}

	// 回调拿到的必须是副本：改它不能影响客户端状态
	got["__puus"] = "MUTATED"
	if qc.CookieSnapshot()["__puus"] != "NEW" {
		t.Error("handler received a live map, mutating it changed client state")
	}
}

func TestCookieHeaderIsSortedForStableOutput(t *testing.T) {
	qc := newTestClient(t, "z=1; a=2; m=3")

	first := qc.cookieHeader()
	for i := 0; i < 20; i++ {
		if got := qc.cookieHeader(); got != first {
			t.Fatalf("cookie header is not stable across calls:\n  first: %s\n  later: %s", first, got)
		}
	}
	if first != "a=2; m=3; z=1" {
		t.Errorf("cookieHeader = %q, want sorted a; m; z", first)
	}
}

func TestRefreshPuusStripsValueBeforeRequesting(t *testing.T) {
	var seenCookie string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenCookie = r.Header.Get("Cookie")
		// 服务端只在请求缺 __puus 时补发（实测行为）
		if !strings.Contains(seenCookie, "__puus=") {
			w.Header().Add("Set-Cookie", "__puus=REFRESHED; Path=/; HttpOnly")
		}
		_, _ = w.Write([]byte(`{"status":200,"code":0,"message":"ok"}`))
	}))
	defer server.Close()

	qc := newTestClient(t, "__pus=PUS; __puus=OLD; ctoken=CT")
	qc.SetBaseURL(server.URL)

	if err := qc.RefreshPuus(); err != nil {
		t.Fatalf("RefreshPuus() error = %v", err)
	}

	if strings.Contains(seenCookie, "__puus=") {
		t.Errorf("request carried __puus, server will not reissue: %q", seenCookie)
	}
	if !strings.Contains(seenCookie, "__pus=PUS") {
		t.Errorf("request dropped __pus, which would look like a guest: %q", seenCookie)
	}
	if got := qc.CookieSnapshot()["__puus"]; got != "REFRESHED" {
		t.Errorf("__puus = %q, want REFRESHED", got)
	}
	if got := qc.CookieSnapshot()["ctoken"]; got != "CT" {
		t.Errorf("unrelated field lost: ctoken = %q", got)
	}
}

func TestRefreshPuusDoesNotRotateWhenServerReturnsNothing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":200,"code":0,"message":"ok"}`))
	}))
	defer server.Close()

	qc := newTestClient(t, "__pus=PUS; __puus=OLD")
	qc.SetBaseURL(server.URL)

	if err := qc.RefreshPuus(); err != nil {
		t.Fatalf("server returning no Set-Cookie must not be an error, got %v", err)
	}
	if got := qc.CookieSnapshot()["__puus"]; got != "OLD" {
		t.Errorf("__puus = %q, want unchanged OLD", got)
	}
}

func TestRefreshPuusReportsExpiredSession(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"status":401,"code":31001,"message":"require login [guest]"}`))
	}))
	defer server.Close()

	qc := newTestClient(t, "__pus=PUS; __puus=OLD")
	qc.SetBaseURL(server.URL)

	err := qc.RefreshPuus()
	if err == nil {
		t.Fatal("expected error for 401 response")
	}
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("error should mention the status, got %v", err)
	}
}

func TestRefreshPuusRequiresPuusToBePresent(t *testing.T) {
	qc := newTestClient(t, "__pus=PUS; ctoken=CT")

	if err := qc.RefreshPuus(); err == nil {
		t.Fatal("expected error when __puus is absent, otherwise the request would be pointless")
	}
}

func TestConcurrentMergeAndReadIsRaceFree(t *testing.T) {
	// 并行分片上传会同时拼 Cookie 头，而轮换在另一个 goroutine 里发生。
	// 用 -race 跑本用例即可验证锁确实覆盖了读写两侧。
	qc := newTestClient(t, "__pus=PUS; __puus=OLD")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp := &http.Response{Header: http.Header{}}
			resp.Header.Add("Set-Cookie", "__puus=V"+string(rune('A'+i))+"; Path=/")
			for j := 0; j < 20; j++ {
				qc.mergeResponseCookies(resp)
			}
		}(i)
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = qc.cookieHeader()
				_ = qc.CookieSnapshot()
			}
		}()
	}
	wg.Wait()

	if qc.CookieSnapshot()["__pus"] != "PUS" {
		t.Error("__pus must survive concurrent rotation")
	}
}
