package sdk

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/zhangjingwei/kuake_cli/sdk/validation"
)

// NewQuarkClient creates a Quark Drive client.
// Panics if no cookie is provided — set KUAKE_COOKIE or KUAKE_PUS+KUAKE_PUUS.
func NewQuarkClient(cookies ...string) *QuarkClient {
	var initialToken string
	if len(cookies) > 0 && cookies[0] != "" {
		initialToken = cookies[0]
	} else {
		panic("KUAKE_COOKIE is not set; export KUAKE_COOKIE=<cookie> before starting")
	}

	// 从环境变量读取调试开关
	// 0 关闭，1 开启
	debugEnv := os.Getenv("KUake_DEBUG")
	isDebugEnv := debugEnv == "1"

	client := &QuarkClient{
		baseURL:          DRIVE_DOMAIN,    // 使用 DRIVE_DOMAIN 常量
		accessToken:      initialToken,    // 当前使用的 token
		accessTokens:     []string{initialToken},
		currentTokenIdx:  0,
		authCheckTimeout: 5 * time.Minute, // 默认5分钟内缓存认证检查结果
		failedTokens:     make(map[int]bool),
		Debug:            isDebugEnv, // 从环境变量读取，默认关闭
		HttpClient: &http.Client{
			Timeout: 30 * time.Second, // 普通 API 请求的超时时间，上传请求使用动态超时
		},
	}
	// 解析 cookie
	client.cookies = client.parseCookie(initialToken)
	return client
}

// SetBaseURL 设置自定义 API 基础 URL。
// 入参经 TrimSpace 后须非空，且为可解析的 http/https URL；否则忽略本次设置并保留原 baseURL（本方法无 error 返回，与现有 API 一致）。
func (qc *QuarkClient) SetBaseURL(baseURL string) {
	baseURL = strings.TrimSpace(baseURL)
	if err := validation.NonEmpty().Validate(baseURL); err != nil {
		return
	}
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return
	}
	qc.baseURL = baseURL
}

// GetCookies 返回解析后的 cookie 字典。无外部输入参数，不进行入参校验。
func (qc *QuarkClient) GetCookies() map[string]string {
	return qc.cookies
}

// parseCookie 解析 cookie 字符串为字典
// 参考 Python 的 SimpleCookie 实现
func (qc *QuarkClient) parseCookie(cookieStr string) map[string]string {
	cookies := make(map[string]string)

	// 按分号分割 cookie
	cookieParts := splitCookieString(cookieStr)

	for _, part := range cookieParts {
		part = trimSpace(part)
		if part == "" {
			continue
		}

		// 查找等号位置
		eqIndex := -1
		for i, char := range part {
			if char == '=' {
				eqIndex = i
				break
			}
		}

		if eqIndex == -1 {
			continue
		}

		key := trimSpace(part[:eqIndex])
		value := trimSpace(part[eqIndex+1:])

		if key != "" {
			cookies[key] = value
		}
	}

	return cookies
}

// splitCookieString 分割 cookie 字符串，处理引号内的分号
func splitCookieString(s string) []string {
	var parts []string
	var current strings.Builder
	inQuotes := false

	for _, char := range s {
		if char == '"' {
			inQuotes = !inQuotes
			current.WriteRune(char)
		} else if char == ';' && !inQuotes {
			parts = append(parts, current.String())
			current.Reset()
		} else {
			current.WriteRune(char)
		}
	}

	if current.Len() > 0 {
		parts = append(parts, current.String())
	}

	return parts
}

// trimSpace 去除字符串两端的空白字符
func trimSpace(s string) string {
	return strings.TrimSpace(s)
}

// switchToNextToken 切换到下一个可用的 token
func (qc *QuarkClient) switchToNextToken() error {
	qc.failedTokensMutex.Lock()
	defer qc.failedTokensMutex.Unlock()

	// 标记当前 token 为失败
	qc.failedTokens[qc.currentTokenIdx] = true

	// 查找下一个可用的 token
	for i := 0; i < len(qc.accessTokens); i++ {
		nextIdx := (qc.currentTokenIdx + 1 + i) % len(qc.accessTokens)
		if !qc.failedTokens[nextIdx] {
			// 找到可用的 token，切换
			qc.currentTokenIdx = nextIdx
			qc.accessToken = qc.accessTokens[nextIdx]
			qc.cookies = qc.parseCookie(qc.accessToken)
			// 重置认证缓存
			qc.authCheckValid = false
			return nil
		}
	}

	// 所有 token 都已失败
	return fmt.Errorf("all access tokens have failed")
}

// checkAuth 检查用户登录状态
// 如果缓存有效则直接返回，否则调用 GetUserInfo 检查
// 若认证失败且配置了多个 token：在非上传流程中自动切换到下一个 token；上传进行中（activeUploads>0）不切换，直接返回错误
func (qc *QuarkClient) checkAuth() error {
	qc.authCheckMutex.RLock()
	// 检查缓存是否有效
	if qc.authCheckValid && time.Since(qc.lastAuthCheck) < qc.authCheckTimeout {
		qc.authCheckMutex.RUnlock()
		return nil // 缓存有效，直接返回
	}
	qc.authCheckMutex.RUnlock()

	// 缓存无效或过期，重新检查
	qc.authCheckMutex.Lock()
	defer qc.authCheckMutex.Unlock()

	// 双重检查，避免并发时重复请求
	if qc.authCheckValid && time.Since(qc.lastAuthCheck) < qc.authCheckTimeout {
		return nil
	}

	// 调用 GetUserInfo 检查登录状态
	userInfoResp, err := qc.GetUserInfo()
	if err != nil {
		qc.authCheckValid = false
		return err
	}

	// 检查 StandardResponse 的 Success 字段
	if !userInfoResp.Success {
		qc.authCheckValid = false

		// 上传会话期间禁止自动换 token，避免并行分片与其它路径并发读写 cookies
		if qc.activeUploads.Load() > 0 {
			return fmt.Errorf("authentication failed")
		}

		// 如果有多个 token，尝试切换到下一个
		if len(qc.accessTokens) > 1 {
			if switchErr := qc.switchToNextToken(); switchErr != nil {
				return fmt.Errorf("authentication failed: all tokens invalid")
			}
			// 切换成功，重新尝试认证
			retryResp, retryErr := qc.GetUserInfo()
			if retryErr != nil {
				return retryErr
			}
			// 检查重试后的 StandardResponse
			if !retryResp.Success {
				return fmt.Errorf("authentication failed after token switch")
			}
			// 重新认证成功，更新缓存
			qc.authCheckValid = true
			qc.lastAuthCheck = time.Now()
			return nil
		}

		return fmt.Errorf("authentication failed")
	}

	// 更新缓存
	qc.authCheckValid = true
	qc.lastAuthCheck = time.Now()
	return nil
}

// makeRequest 发起 HTTP 请求并解析 JSON 响应
// urlOrEndpoint: 可以是完整 URL（以 http:// 或 https:// 开头）或相对路径 endpoint
// 如果是完整 URL，直接使用；如果是相对路径，会拼接 baseURL 并添加查询参数 pr=ucpro&fr=pc
// skipAuth: 是否跳过认证检查（用于避免死锁，当 checkAuth 调用 GetUserInfo 时使用）
// 返回解析后的 JSON 数据（map[string]interface{}）和错误
func (qc *QuarkClient) makeRequest(method, urlOrEndpoint string, body io.Reader, headers map[string]string, skipAuth ...bool) (map[string]interface{}, error) {
	// 在请求前检查用户登录状态（除非明确跳过）
	shouldSkipAuth := len(skipAuth) > 0 && skipAuth[0]
	if !shouldSkipAuth {
		if err := qc.checkAuth(); err != nil {
			return nil, err
		}
	}

	var reqURL string
	// 判断是完整 URL 还是相对路径
	if strings.HasPrefix(urlOrEndpoint, "http://") || strings.HasPrefix(urlOrEndpoint, "https://") {
		// 完整 URL，直接使用
		reqURL = urlOrEndpoint
	} else {
		// 相对路径，拼接 baseURL
		reqURL = qc.baseURL + urlOrEndpoint

		// 添加基础查询参数
		parsedURL, err := url.Parse(reqURL)
		if err != nil {
			return nil, fmt.Errorf("invalid URL: %w", err)
		}

		query := parsedURL.Query()
		query.Set("pr", "ucpro")
		query.Set("fr", "pc")
		parsedURL.RawQuery = query.Encode()
		reqURL = parsedURL.String()
	}

	req, err := http.NewRequest(method, reqURL, body)
	if err != nil {
		return nil, fmt.Errorf("create request failed: %w", err)
	}

	// 设置默认 headers（参考浏览器实际请求）
	// 将 cookie map 转换为字符串格式: "key1=value1; key2=value2"
	// cookieHeader 内部持读锁并排序，见 cookie_rotation.go
	req.Header.Set("Cookie", qc.cookieHeader())
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Pragma", "no-cache")
	req.Header.Set("Priority", "u=1, i")
	req.Header.Set("Referer", "https://pan.quark.cn/list")
	req.Header.Set("Sec-Ch-Ua", `"Chromium";v="142", "Google Chrome";v="142", "Not_A Brand";v="99"`)
	req.Header.Set("Sec-Ch-Ua-Arch", `"x86"`)
	req.Header.Set("Sec-Ch-Ua-Bitness", `"64"`)
	req.Header.Set("Sec-Ch-Ua-Full-Version", `"142.0.7444.163"`)
	req.Header.Set("Sec-Ch-Ua-Full-Version-List", `"Chromium";v="142.0.7444.163", "Google Chrome";v="142.0.7444.163", "Not_A Brand";v="99.0.0.0"`)
	req.Header.Set("Sec-Ch-Ua-Mobile", "?0")
	req.Header.Set("Sec-Ch-Ua-Model", `""`)
	req.Header.Set("Sec-Ch-Ua-Platform", `"Windows"`)
	req.Header.Set("Sec-Ch-Ua-Platform-Version", `"19.0.0"`)
	req.Header.Set("Sec-Ch-Ua-Wow64", "?0")
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Safari/537.36")
	req.Header.Set("Origin", "https://pan.quark.cn")

	// 只在有 body 时设置 Content-Type
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	// 设置自定义 headers
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := qc.HttpClient.Do(req)
	if err != nil {
		// 检查是否是超时错误
		if strings.Contains(err.Error(), "timeout") || strings.Contains(err.Error(), "deadline exceeded") {
			return nil, fmt.Errorf("request timeout")
		}
		// 检查是否是 DNS 解析错误
		if strings.Contains(err.Error(), "no such host") || strings.Contains(err.Error(), "lookup") {
			return nil, fmt.Errorf("DNS resolution failed")
		}
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	// 服务端可能随响应轮换 __puus（会话凭证）。先合并再读 body，
	// 这样即使下面的解析失败，新凭证也不会丢。
	qc.mergeResponseCookies(resp)

	// 读取响应体
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response failed: %w", err)
	}

	// 如果开启调试，输出请求和响应信息
	if qc.Debug {
		fmt.Printf("\n[调试] 请求: %s %s\n", method, reqURL)
		fmt.Printf("[调试] 状态码: %d\n", resp.StatusCode)
		fmt.Printf("[调试] 响应内容: %s\n\n", string(bodyBytes))
	}

	// 检查HTTP状态码，如果>=400表示请求失败
	// 尝试解析响应体获取具体错误信息
	if resp.StatusCode >= 400 {
		// 尝试解析响应体为JSON，提取错误消息
		var errorResp map[string]interface{}
		if err := json.Unmarshal(bodyBytes, &errorResp); err == nil {
			// 成功解析JSON，尝试提取message字段
			if msg, ok := errorResp["message"].(string); ok && msg != "" {
				return nil, fmt.Errorf("status %d: %s", resp.StatusCode, msg)
			}
			// 如果没有message字段，尝试提取errmsg字段
			if msg, ok := errorResp["errmsg"].(string); ok && msg != "" {
				return nil, fmt.Errorf("status %d: %s", resp.StatusCode, msg)
			}
			// 如果都没有，尝试提取code字段
			if code, ok := errorResp["code"].(float64); ok {
				return nil, fmt.Errorf("status %d, code %.0f", resp.StatusCode, code)
			}
		}
		// 如果无法解析JSON或没有找到错误消息，返回原始响应体（限制长度）
		bodyStr := string(bodyBytes)
		if len(bodyStr) > 500 {
			bodyStr = bodyStr[:500] + "..."
		}
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, bodyStr)
	}

	// 解析JSON响应体
	var jsonResp map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &jsonResp); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	return jsonResp, nil
}

// parseResponse 将 map[string]interface{} 转换为指定的结构体
func (qc *QuarkClient) parseResponse(respMap map[string]interface{}, target interface{}) error {
	jsonData, err := json.Marshal(respMap)
	if err != nil {
		return fmt.Errorf("marshal failed: %w", err)
	}
	if err := json.Unmarshal(jsonData, target); err != nil {
		return fmt.Errorf("unmarshal failed: %w", err)
	}
	return nil
}

// ConvertToFileInfo 将 QuarkFileInfo 转换为 FileInfo。
// 对 fid、file_name 做非空校验；校验失败返回 nil（无 error 返回，与现有 API 一致）。
func (qc *QuarkClient) ConvertToFileInfo(qf QuarkFileInfo) *FileInfo {
	if err := validation.NonEmpty().Validate(qf.Fid); err != nil {
		return nil
	}
	if err := validation.NonEmpty().Validate(qf.Name); err != nil {
		return nil
	}
	return &FileInfo{
		Name:        qf.Name,
		Path:        qf.Path,
		Size:        qf.Size,
		ModTime:     time.Unix(qf.ModifyTime, 0),
		IsDirectory: qf.IsDirectory,
	}
}

// getOSSAuthKey 获取 OSS 请求的 Authorization Key
// authMeta: OSS 请求的认证元数据字符串
// authInfo: 从预上传响应中获取的 auth_info
// taskID: 任务ID
// 返回 Authorization Key 和错误
func (qc *QuarkClient) getOSSAuthKey(authMeta string, authInfo json.RawMessage, taskID string) (string, error) {
	authData := map[string]interface{}{
		"auth_info": authInfo,
		"auth_meta": authMeta,
		"task_id":   taskID,
	}

	jsonData, err := json.Marshal(authData)
	if err != nil {
		return "", fmt.Errorf("marshal auth data failed: %w", err)
	}

	respMap, err := qc.makeRequest("POST", FILE_UPLOAD_AUTH, bytes.NewBuffer(jsonData), nil)
	if err != nil {
		return "", err
	}

	var authResp AuthResponse
	if err := qc.parseResponse(respMap, &authResp); err != nil {
		return "", err
	}

	if authResp.Code != 0 || authResp.Status != 200 {
		return "", fmt.Errorf("auth failed: code=%d", authResp.Code)
	}

	return authResp.Data.AuthKey, nil
}

// newRequestWithHeaders 创建请求并设置头部（通过多态处理）
// method: HTTP 方法
// url: 请求 URL
// body: 请求体
// headerBuilder: 头部构建器，如果为 nil 则使用默认的 API 请求头部
// 返回 *http.Request 和错误
func (qc *QuarkClient) newRequestWithHeaders(method, url string, body io.Reader, headerBuilder RequestHeaderBuilder) (*http.Request, error) {
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		return nil, fmt.Errorf("create request failed: %w", err)
	}

	// 如果提供了自定义头部构建器，使用它；否则使用默认的 API 请求头部
	if headerBuilder != nil {
		if err := headerBuilder.BuildHeaders(req, qc); err != nil {
			return nil, fmt.Errorf("build headers failed: %w", err)
		}
	} else {
		// 默认的 API 请求头部
		qc.setDefaultAPIHeaders(req)
	}

	return req, nil
}

// setDefaultAPIHeaders 设置默认的 API 请求头部
func (qc *QuarkClient) setDefaultAPIHeaders(req *http.Request) {
	// cookieHeader 内部持读锁并排序，见 cookie_rotation.go
	req.Header.Set("Cookie", qc.cookieHeader())
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Pragma", "no-cache")
	req.Header.Set("Priority", "u=1, i")
	req.Header.Set("Referer", "https://pan.quark.cn/list")
	req.Header.Set("Sec-Ch-Ua", `"Chromium";v="142", "Google Chrome";v="142", "Not_A Brand";v="99"`)
	req.Header.Set("Sec-Ch-Ua-Arch", `"x86"`)
	req.Header.Set("Sec-Ch-Ua-Bitness", `"64"`)
	req.Header.Set("Sec-Ch-Ua-Full-Version", `"142.0.7444.163"`)
	req.Header.Set("Sec-Ch-Ua-Full-Version-List", `"Chromium";v="142.0.7444.163", "Google Chrome";v="142.0.7444.163", "Not_A Brand";v="99.0.0.0"`)
	req.Header.Set("Sec-Ch-Ua-Mobile", "?0")
	req.Header.Set("Sec-Ch-Ua-Model", `""`)
	req.Header.Set("Sec-Ch-Ua-Platform", `"Windows"`)
	req.Header.Set("Sec-Ch-Ua-Platform-Version", `"19.0.0"`)
	req.Header.Set("Sec-Ch-Ua-Wow64", "?0")
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Safari/537.36")
	req.Header.Set("Origin", "https://pan.quark.cn")

	if req.Body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
}

// isSSRFProtectedURL 检查 URL 是否存在 SSRF 风险
// 阻止访问本地地址、私有 IP 和元数据服务
func isSSRFProtectedURL(url *url.URL) error {
	if url == nil {
		return fmt.Errorf("URL is nil")
	}

	scheme := url.Scheme
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("invalid URL scheme: %s", scheme)
	}

	host := url.Hostname()
	if host == "" {
		return fmt.Errorf("empty hostname")
	}

	// 阻止常见本地主机名
	lowerHost := strings.ToLower(host)
	if lowerHost == "localhost" || lowerHost == "127.0.0.1" || lowerHost == "::1" {
		return fmt.Errorf("SSRF prevention: blocked request to localhost")
	}

	// 阻止元数据服务地址
	metadataServices := []string{
		"169.254.169.254", // AWS metadata
		"100.100.100.200", // Alibaba Cloud metadata
		"metadata.google", // Google Cloud metadata
		"metadata.azure.com",
	}
	for _, ms := range metadataServices {
		if strings.Contains(lowerHost, ms) {
			return fmt.Errorf("SSRF prevention: blocked request to metadata service")
		}
	}

	// 阻止私有 IP 地址
	ip := net.ParseIP(host)
	if ip != nil {
		if isPrivateIP(ip) {
			return fmt.Errorf("SSRF prevention: blocked request to private IP %s", host)
		}
	}

	return nil
}

// isPrivateIP 检查 IP 是否为私有地址
func isPrivateIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	// 10.0.0.0/8
	if ip4 := ip.To4(); ip4 != nil {
		return ip4[0] == 10 ||
			ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31 ||
			ip4[0] == 192 && ip4[1] == 168 ||
			ip4[0] == 127
	}
	// IPv6 localhost
	if ip.To16() != nil && ip.IsLoopback() {
		return true
	}
	return false
}

// doOSSRequest 执行 OSS 上传请求（无超时限制，避免 HttpClient.Timeout 的影响）
func (qc *QuarkClient) doOSSRequest(req *http.Request) (*http.Response, error) {
	// SSRF 防护：验证 URL
	if err := isSSRFProtectedURL(req.URL); err != nil {
		return nil, err
	}

	// 为 OSS 上传创建无超时限制的客户端
	// 上传请求的超时由 context 控制（30分钟）
	client := &http.Client{
		Transport: &http.Transport{
			// 禁用 HTTP/2，与主客户端保持一致
			TLSNextProto: make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
		},
		// 无超时限制，由 context 控制超时
	}
	return client.Do(req)
}
