package freepbx

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	ucpIndexPath    = "/ucp/"
	ucpAjaxPath     = "/ucp/ajax.php"
	ucpDownloadPath = "/ucp/index.php"
)

var (
	tokenInputRe1 = regexp.MustCompile(`(?i)<input[^>]*\bname\s*=\s*["']token["'][^>]*\bvalue\s*=\s*["']([^"']+)["']`)
	tokenInputRe2 = regexp.MustCompile(`(?i)<input[^>]*\bvalue\s*=\s*["']([^"']+)["'][^>]*\bname\s*=\s*["']token["']`)
)

// AudioStream представляет открытый поток аудиофайла из FreePBX UCP.
type AudioStream struct {
	Body          io.ReadCloser
	ContentType   string
	ContentLength int64
	Filename      string
}

// AudioDownloader описывает интерфейс скачивания аудиозаписи (для моков в тестах).
type AudioDownloader interface {
	DownloadAudio(ctx context.Context, uniqueID, ext string) (*AudioStream, error)
}

// UCPClient выполняет read-only скачивание WAV-записей из FreePBX UCP
// от имени выделенного пользователя (например, crm-recordings).
// Cookies и сессия хранятся строго в памяти и никогда не пишутся на диск или в логи.
type UCPClient struct {
	baseURL   string
	username  string
	password  string
	transport *http.Transport
	sem       chan struct{}

	mu         sync.Mutex
	httpClient *http.Client
	loggedIn   bool
	sessionGen uint64
}

func NewUCPClient(cfg Config, transport *http.Transport) *UCPClient {
	return &UCPClient{
		baseURL:   cfg.BaseURL,
		username:  cfg.UCPUsername,
		password:  cfg.UCPPassword,
		transport: transport,
		sem:       make(chan struct{}, cfg.MaxAudioConcur),
	}
}

// DownloadAudio скачивает WAV-запись звонка из FreePBX UCP.
// При истечении сессии (401 или не-аудио ответ с формой входа) автоматически
// выполняет повторную авторизацию и делает ровно один retry.
func (u *UCPClient) DownloadAudio(ctx context.Context, uniqueID, ext string) (*AudioStream, error) {
	select {
	case u.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, mapContextErr(ctx.Err())
	}

	stream, err := u.downloadWithRetry(ctx, uniqueID, ext)
	if err != nil {
		<-u.sem
		return nil, err
	}

	// Освобождаем слот семафора после закрытия потока хендлером.
	stream.Body = &semReadCloser{ReadCloser: stream.Body, release: func() { <-u.sem }}
	return stream, nil
}

func (u *UCPClient) downloadWithRetry(ctx context.Context, uniqueID, ext string) (*AudioStream, error) {
	msgid := strings.ReplaceAll(uniqueID, ".", "_")
	params := url.Values{
		"quietmode": {"1"},
		"module":    {"cdr"},
		"command":   {"download"},
		"msgid":     {msgid},
		"ext":       {ext},
	}
	targetURL := u.baseURL + ucpDownloadPath + "?" + params.Encode()

	for attempt := 0; attempt < 2; attempt++ {
		client, gen, err := u.ensureSession(ctx, 0, false)
		if err != nil {
			return nil, err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, err
		}

		resp, err := client.Do(req)
		if err != nil {
			return nil, mapNetErr(err)
		}

		ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))

		// Успешный аудиопоток: отдаём тело напрямую вызывающей стороне.
		if resp.StatusCode == http.StatusOK && strings.HasPrefix(ct, "audio/") {
			filename := parseDownloadFilename(resp.Header.Get("Content-Disposition"), uniqueID)
			return &AudioStream{
				Body:          resp.Body,
				ContentType:   "audio/wav",
				ContentLength: resp.ContentLength,
				Filename:      filename,
			}, nil
		}

		// Читаем небольшую часть тела, чтобы отличить истёкшую сессию от 403/404.
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()

		// Истёкшая сессия: FreePBX возвращает 401 {"status":"false","message":"forbidden"}
		// либо 200 с HTML-страницей входа frm-login.
		if isSessionExpired(resp.StatusCode, ct, snippet) {
			if attempt == 0 {
				if _, _, err := u.ensureSession(ctx, gen, true); err != nil {
					return nil, err
				}
				continue
			}
			return nil, fmt.Errorf("%w: ucp session unauthorized", ErrUpstreamUnavailable)
		}

		// Нет прав на этот внутренний номер (например, ext не входит в CDR Access).
		if resp.StatusCode == http.StatusForbidden {
			return nil, fmt.Errorf("%w: no access to extension %s", ErrForbidden, ext)
		}

		// Для несуществующего msgid FreePBX 17 падает с Whoops HTTP 500
		// ("Trying to access array offset on value of type bool").
		if resp.StatusCode == http.StatusNotFound ||
			(resp.StatusCode == http.StatusInternalServerError && strings.Contains(string(snippet), "Whoops")) {
			return nil, fmt.Errorf("%w: recording not found", ErrNotFound)
		}

		return nil, fmt.Errorf("%w: ucp download HTTP %d (content-type=%s)", ErrUpstreamUnavailable, resp.StatusCode, ct)
	}

	return nil, ErrUpstreamUnavailable
}

func isSessionExpired(status int, contentType string, snippet []byte) bool {
	if status == http.StatusUnauthorized {
		return true
	}
	if status == http.StatusOK && !strings.HasPrefix(contentType, "audio/") {
		lower := strings.ToLower(string(snippet))
		if strings.Contains(lower, "frm-login") ||
			strings.Contains(lower, "forbidden") ||
			strings.Contains(lower, "login") {
			return true
		}
	}
	return false
}

// ensureSession возвращает авторизованный http.Client.
// Если forceRelogin == true, повторно логинится только если другой поток ещё не обновил сессию.
func (u *UCPClient) ensureSession(ctx context.Context, failedGen uint64, forceRelogin bool) (*http.Client, uint64, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	if u.loggedIn && u.httpClient != nil {
		if !forceRelogin || u.sessionGen != failedGen {
			return u.httpClient, u.sessionGen, nil
		}
	}

	client, err := u.loginLocked(ctx)
	if err != nil {
		u.loggedIn = false
		return nil, u.sessionGen, err
	}

	u.httpClient = client
	u.loggedIn = true
	u.sessionGen++
	return u.httpClient, u.sessionGen, nil
}

func (u *UCPClient) loginLocked(ctx context.Context) (*http.Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}

	client := &http.Client{
		Transport: u.transport,
		Jar:       jar,
		Timeout:   60 * time.Second,
	}

	// Шаг 1. GET /ucp/ — получаем cookies и скрытое поле token формы frm-login.
	req1, err := http.NewRequestWithContext(ctx, http.MethodGet, u.baseURL+ucpIndexPath, nil)
	if err != nil {
		return nil, err
	}
	resp1, err := client.Do(req1)
	if err != nil {
		return nil, mapNetErr(err)
	}
	htmlBytes, readErr := io.ReadAll(io.LimitReader(resp1.Body, 2<<20))
	resp1.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("%w: read ucp login page: %v", ErrUpstreamUnavailable, readErr)
	}
	if resp1.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: ucp login page HTTP %d", ErrUpstreamUnavailable, resp1.StatusCode)
	}

	token := extractLoginToken(htmlBytes)
	if token == "" {
		return nil, fmt.Errorf("%w: ucp login token not found in html", ErrUpstreamUnavailable)
	}

	// Шаг 2. POST /ucp/ajax.php?module=userman&command=checkPasswordReminder
	b64Pass := base64.StdEncoding.EncodeToString([]byte(u.password))
	form2 := url.Values{
		"username":   {u.username},
		"password":   {b64Pass},
		"loginpanel": {"ucp"},
	}
	req2, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		u.baseURL+ucpAjaxPath+"?module=userman&command=checkPasswordReminder",
		strings.NewReader(form2.Encode()),
	)
	if err != nil {
		return nil, err
	}
	req2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req2.Header.Set("X-Requested-With", "XMLHttpRequest")

	resp2, err := client.Do(req2)
	if err != nil {
		return nil, mapNetErr(err)
	}
	body2, readErr := io.ReadAll(io.LimitReader(resp2.Body, 1<<20))
	resp2.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("%w: read ucp step2: %v", ErrUpstreamUnavailable, readErr)
	}
	if resp2.StatusCode != http.StatusOK || !ucpStatusOK(body2) {
		return nil, fmt.Errorf("%w: ucp checkPasswordReminder failed (HTTP %d)", ErrUpstreamUnavailable, resp2.StatusCode)
	}

	// Шаг 3. POST /ucp/ajax.php — основная авторизация.
	form3 := url.Values{
		"module":   {"User"},
		"command":  {"login"},
		"username": {u.username},
		"password": {u.password},
		"token":    {token},
		"email":    {""},
	}
	req3, err := http.NewRequestWithContext(ctx, http.MethodPost, u.baseURL+ucpAjaxPath, strings.NewReader(form3.Encode()))
	if err != nil {
		return nil, err
	}
	req3.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req3.Header.Set("X-Requested-With", "XMLHttpRequest")

	resp3, err := client.Do(req3)
	if err != nil {
		return nil, mapNetErr(err)
	}
	body3, readErr := io.ReadAll(io.LimitReader(resp3.Body, 1<<20))
	resp3.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("%w: read ucp login: %v", ErrUpstreamUnavailable, readErr)
	}
	if resp3.StatusCode != http.StatusOK || !ucpStatusOK(body3) {
		return nil, fmt.Errorf("%w: ucp login failed (HTTP %d)", ErrUpstreamUnavailable, resp3.StatusCode)
	}

	return client, nil
}

func extractLoginToken(html []byte) string {
	if m := tokenInputRe1.FindSubmatch(html); len(m) == 2 {
		return string(m[1])
	}
	if m := tokenInputRe2.FindSubmatch(html); len(m) == 2 {
		return string(m[1])
	}
	return ""
}

func ucpStatusOK(raw []byte) bool {
	var res struct {
		Status any `json:"status"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return false
	}
	switch v := res.Status.(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(v, "true")
	default:
		return false
	}
}

func parseDownloadFilename(headerVal, uniqueID string) string {
	if headerVal != "" {
		if _, params, err := mime.ParseMediaType(headerVal); err == nil {
			if name := strings.TrimSpace(params["filename"]); name != "" {
				// Убираем возможные разделители путей для безопасности заголовка.
				name = strings.ReplaceAll(name, "/", "_")
				name = strings.ReplaceAll(name, "\\", "_")
				return name
			}
		}
	}
	safeID := strings.ReplaceAll(uniqueID, ".", "_")
	return "recording-" + safeID + ".wav"
}

type semReadCloser struct {
	io.ReadCloser
	once    sync.Once
	release func()
}

func (s *semReadCloser) Close() error {
	err := s.ReadCloser.Close()
	s.once.Do(s.release)
	return err
}
