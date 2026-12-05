package sdk

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// Cookie 轮换与续期。
//
// ## 背景
//
// 夸克的登录态是两层凭证：
//
//	__pus   身份凭证，有效期以周计，服务端**不会**重新下发
//	__puus  会话凭证，有效期只有数小时，但**可以无限续**
//
// 客户端一直把 cookie 当静态字符串使用，于是 __puus 一过期就整体失效，
// 表现为「运行一段时间后所有请求都报登录失败」，而同样的 cookie 在
// 浏览器里边用边续、可以长期有效。
//
// ## 服务端的换值规则（实测）
//
//	请求带完整 cookie           → 响应无 Set-Cookie
//	请求**去掉** __puus 后发出  → 响应下发新的 __puus
//	请求去掉 __pus 后发出       → 401，说明 __pus 不可续、删了就成游客
//
// 所以两件事都要做：
//
//  1. 每次响应都合并 Set-Cookie 里的轮换字段（服务端偶尔会顺带换值）；
//  2. 提供 RefreshPuus 主动续期：临时剥掉 __puus 发一次请求，拿回新值。
//
// 只做第 1 件不够 —— 正常请求里服务端根本不换值。

// trackedCookieNames 服务端可能随响应轮换的字段。
//
// 只合并这几个，不整串替换：响应里的 Set-Cookie 常常含统计类字段
// （埋点、灰度标记等），把它们写进请求头既无用又会让线上行为变得不可预测。
var trackedCookieNames = []string{"__puus", "__pus", "ctoken"}

// cookieHeader 拼出可直接放进 Cookie 请求头的字符串。
//
// 字段按名称排序：Go 的 map 迭代顺序是随机的，不排序会让同一个客户端的
// Cookie 头每次都不一样，不利于服务端做一致性判断，也让抓包和日志难以对比。
func (qc *QuarkClient) cookieHeader() string {
	qc.cookiesMutex.RLock()
	defer qc.cookiesMutex.RUnlock()
	return buildCookieHeader(qc.cookies)
}

func buildCookieHeader(cookies map[string]string) string {
	if len(cookies) == 0 {
		return ""
	}
	names := make([]string, 0, len(cookies))
	for name := range cookies {
		names = append(names, name)
	}
	sort.Strings(names)

	parts := make([]string, 0, len(names))
	for _, name := range names {
		value := cookies[name]
		if value == "" {
			continue
		}
		parts = append(parts, name+"="+value)
	}
	return strings.Join(parts, "; ")
}

// CookieSnapshot 返回当前 cookie 的副本，调用方可以安全地保存或序列化。
// 与 GetCookies 的区别：后者返回内部 map，并发轮换时读到的可能是半更新状态。
func (qc *QuarkClient) CookieSnapshot() map[string]string {
	qc.cookiesMutex.RLock()
	defer qc.cookiesMutex.RUnlock()
	return copyCookies(qc.cookies)
}

func copyCookies(cookies map[string]string) map[string]string {
	out := make(map[string]string, len(cookies))
	for name, value := range cookies {
		out[name] = value
	}
	return out
}

// mergeResponseCookies 把响应里轮换字段的新值合并进客户端 cookie。
//
// 返回是否有字段发生变化；变化时会触发 OnCookiesRotated。
func (qc *QuarkClient) mergeResponseCookies(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	raws := resp.Header.Values("Set-Cookie")
	if len(raws) == 0 {
		return false
	}

	updated := make(map[string]string, len(raws))
	for _, raw := range raws {
		// 一行 Set-Cookie 可能携带多个字段（以逗号分隔），但逗号也是
		// Expires 的一部分，所以先按分号切出 name=value，再逐个比对。
		first := strings.TrimSpace(strings.SplitN(raw, ";", 2)[0])
		eq := strings.Index(first, "=")
		if eq <= 0 {
			continue
		}
		name := strings.TrimSpace(first[:eq])
		value := strings.TrimSpace(first[eq+1:])
		if value == "" || !isTrackedCookie(name) {
			continue
		}
		updated[name] = value
	}
	if len(updated) == 0 {
		return false
	}

	qc.cookiesMutex.Lock()
	changed := false
	for name, value := range updated {
		if qc.cookies[name] != value {
			qc.cookies[name] = value
			changed = true
		}
	}
	snapshot := copyCookies(qc.cookies)
	handler := qc.OnCookiesRotated
	qc.cookiesMutex.Unlock()

	if !changed {
		return false
	}
	if handler != nil {
		handler(snapshot)
	}
	return true
}

func isTrackedCookie(name string) bool {
	for _, tracked := range trackedCookieNames {
		if name == tracked {
			return true
		}
	}
	return false
}

// RefreshPuus 主动续期一次会话凭证，成功后可继续使用原 cookie 而不必重新登录。
//
// 做法与服务端规则对齐：临时去掉 __puus 发一次低权限请求，让服务端重新下发。
// 这是唯一能续的字段；__pus 过期时本方法会返回错误，此时只能重新登录。
//
// 注意：不要在上传进行中调用（activeUploads > 0 时并行分片正拿着 cookie 拼
// 请求头，中途换值会让部分分片用旧值、部分用新值）。需要定时续期的调用方
// 应自行选择空闲时机。
func (qc *QuarkClient) RefreshPuus() error {
	if _, ok := qc.CookieSnapshot()["__puus"]; !ok {
		// 本来就没有，发出去也换不回新值，直接返回可诊断的错误
		return fmt.Errorf("cookie does not contain __puus, cannot refresh")
	}
	stripped := qc.cookieHeaderWithout("__puus")
	if stripped == "" {
		return fmt.Errorf("cookie is empty, cannot refresh")
	}

	// 直接构造请求而不走 makeRequest：makeRequest 会先 checkAuth，
	// 而 checkAuth 失败时会尝试切换 token —— 这里只是想拿一次新值，
	// 不该顺带改变认证状态。
	reqURL := qc.baseURL + CONFIG_ENDPOINT + "?pr=ucpro&fr=pc"
	req, err := http.NewRequest(http.MethodGet, reqURL, nil)
	if err != nil {
		return fmt.Errorf("create refresh request failed: %w", err)
	}
	req.Header.Set("Cookie", stripped)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Referer", "https://pan.quark.cn/list")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Safari/537.36")

	resp, err := qc.HttpClient.Do(req)
	if err != nil {
		return fmt.Errorf("refresh request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("session expired (status 401), login required")
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("refresh request failed: status %d", resp.StatusCode)
	}

	if !qc.mergeResponseCookies(resp) {
		// 服务端没下发新值。不算错误：值可能仍然有效，调用方可以稍后再试。
		return nil
	}
	return nil
}

// cookieHeaderWithout 返回去掉指定字段后的 Cookie 头值。
func (qc *QuarkClient) cookieHeaderWithout(name string) string {
	qc.cookiesMutex.RLock()
	defer qc.cookiesMutex.RUnlock()
	if len(qc.cookies) == 0 {
		return ""
	}
	rest := make(map[string]string, len(qc.cookies))
	for cookieName, value := range qc.cookies {
		if cookieName == name {
			continue
		}
		rest[cookieName] = value
	}
	return buildCookieHeader(rest)
}
