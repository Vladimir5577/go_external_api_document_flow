package freepbx

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	cdrScope         = "gql:cdr:read"
	tokenPath        = "/admin/api/api/token"
	graphqlPath      = "/admin/api/api/gql"
	maxPageBodyBytes = 32 * 1024 * 1024 // 32 МБ предохранитель на одну страницу GraphQL
	tokenRefreshSkew = 60 * time.Second
)

var (
	ErrNotConfigured       = errors.New("freepbx not configured")
	ErrUpstreamUnavailable = errors.New("freepbx upstream unavailable")
	ErrUpstreamTimeout     = errors.New("freepbx upstream timeout")
	ErrForbidden           = errors.New("freepbx forbidden")
	ErrNotFound            = errors.New("freepbx resource not found")

	isoDateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

// CDRRecord представляет одну запись истории звонков из FreePBX GraphQL API.
type CDRRecord struct {
	ID            string `json:"id"`
	UniqueID      string `json:"uniqueid"`
	LinkedID      string `json:"linkedid"`
	Sequence      string `json:"sequence"`
	CallDate      string `json:"calldate"`
	Src           string `json:"src"`
	Dst           string `json:"dst"`
	Duration      int    `json:"duration"`
	Billsec       int    `json:"billsec"`
	Disposition   string `json:"disposition"`
	RecordingFile string `json:"recordingfile"`
}

// CDRFetcher определяет интерфейс выгрузки CDR за один день (удобно для моков в тестах).
type CDRFetcher interface {
	FetchDayCDRs(ctx context.Context, date string) ([]CDRRecord, error)
}

// Client — read-only клиент FreePBX OAuth2 + GraphQL API (scope gql:cdr:read).
type Client struct {
	baseURL      string
	clientID     string
	clientSecret string
	pageSize     int
	maxPages     int
	httpClient   *http.Client
	sem          chan struct{}

	tokenMu     sync.Mutex
	accessToken string
	tokenExpiry time.Time
}

// newHTTPTransport собирает транспорт с поддержкой как проверки по CA-файлу
// (с ServerName = sangoma-freepbx-...internal), так и InsecureSkipVerify.
func newHTTPTransport(cfg Config) (*http.Transport, error) {
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}

	if cfg.CACertPath != "" {
		pemBytes, err := os.ReadFile(cfg.CACertPath)
		if err != nil {
			return nil, fmt.Errorf("read FREEPBX_CA_CERT_PATH: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("parse FREEPBX_CA_CERT_PATH: invalid PEM certificate")
		}
		tlsCfg.RootCAs = pool
		if cfg.TLSServerName != "" {
			tlsCfg.ServerName = cfg.TLSServerName
		}
		tlsCfg.InsecureSkipVerify = cfg.TLSInsecureSkipVerify
	} else {
		tlsCfg.InsecureSkipVerify = cfg.TLSInsecureSkipVerify
	}

	return &http.Transport{
		TLSClientConfig:     tlsCfg,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
	}, nil
}

func NewClient(cfg Config, transport *http.Transport) *Client {
	return &Client{
		baseURL:      cfg.BaseURL,
		clientID:     cfg.ClientID,
		clientSecret: cfg.ClientSecret,
		pageSize:     cfg.PageSize,
		maxPages:     cfg.MaxPages,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   45 * time.Second,
		},
		sem: make(chan struct{}, cfg.MaxConcurrent),
	}
}

// FetchDayCDRs постранично выгружает все CDR за один конкретный день (YYYY-MM-DD).
// Дубликаты на стыке страниц (если в текущий день поступают новые звонки) отфильтровываются.
func (c *Client) FetchDayCDRs(ctx context.Context, date string) ([]CDRRecord, error) {
	if !isoDateRe.MatchString(date) {
		return nil, fmt.Errorf("invalid date format: %q", date)
	}

	select {
	case c.sem <- struct{}{}:
		defer func() { <-c.sem }()
	case <-ctx.Done():
		return nil, mapContextErr(ctx.Err())
	}

	var (
		all    []CDRRecord
		seen   = make(map[string]struct{})
		offset = 0
	)

	for page := 0; page < c.maxPages; page++ {
		batch, err := c.fetchPage(ctx, date, c.pageSize, offset)
		if err != nil {
			return nil, err
		}

		for _, rec := range batch {
			key := dedupKey(rec)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			all = append(all, rec)
		}

		// totalCount в FreePBX возвращает общее число строк всей таблицы CDR,
		// поэтому единственный надёжный критерий конца выборки — неполная страница.
		if len(batch) < c.pageSize {
			break
		}
		offset += len(batch)
	}

	return all, nil
}

// dedupKey строит ключ строки CDR для защиты от дублей на стыке страниц.
// ВАЖНО: поле GraphQL `id` в FreePBX равно base64("cdr:" + uniqueid) и НЕ уникально
// для отдельной строки CDR — несколько плеч одного вызова (например, перевод или очередь)
// имеют одинаковые id и uniqueid, но разные sequence / calldate / disposition / duration.
func dedupKey(r CDRRecord) string {
	return r.UniqueID + "|" + r.Sequence + "|" + r.CallDate + "|" + r.Src + "|" + r.Dst + "|" +
		r.Disposition + "|" + strconv.Itoa(r.Duration) + "|" + strconv.Itoa(r.Billsec) + "|" + r.RecordingFile
}

type gqlRequest struct {
	Query string `json:"query"`
}

type gqlResponse struct {
	Data *struct {
		FetchAllCdrs *struct {
			Status  bool        `json:"status"`
			Message string      `json:"message"`
			CDRs    []CDRRecord `json:"cdrs"`
		} `json:"fetchAllCdrs"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

func (c *Client) fetchPage(ctx context.Context, date string, first, after int) ([]CDRRecord, error) {
	// Запрос строго read-only (query), pageInfo намеренно не запрашивается (вызывает ошибку FreePBX).
	query := fmt.Sprintf(
		`{ fetchAllCdrs(first: %d, after: %d, startDate: "%s", endDate: "%s", orderby: date) { status message cdrs { id uniqueid linkedid sequence calldate src dst duration billsec disposition recordingfile } } }`,
		first, after, date, date,
	)

	bodyBytes, err := json.Marshal(gqlRequest{Query: query})
	if err != nil {
		return nil, err
	}

	for attempt := 0; attempt < 2; attempt++ {
		token, err := c.getToken(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+graphqlPath, bytes.NewReader(bodyBytes))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, mapNetErr(err)
		}

		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxPageBodyBytes))
		resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("%w: read body: %v", ErrUpstreamUnavailable, readErr)
		}

		if resp.StatusCode == http.StatusUnauthorized {
			c.invalidateToken(token)
			if attempt == 0 {
				continue
			}
			return nil, fmt.Errorf("%w: unauthorized", ErrUpstreamUnavailable)
		}

		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%w: graphql HTTP %d", ErrUpstreamUnavailable, resp.StatusCode)
		}

		var parsed gqlResponse
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, fmt.Errorf("%w: invalid graphql json: %v", ErrUpstreamUnavailable, err)
		}
		if len(parsed.Errors) > 0 {
			msg := parsed.Errors[0].Message
			if attempt == 0 && strings.Contains(strings.ToLower(msg), "unauthor") {
				c.invalidateToken(token)
				continue
			}
			return nil, fmt.Errorf("%w: graphql error: %s", ErrUpstreamUnavailable, msg)
		}
		if parsed.Data == nil || parsed.Data.FetchAllCdrs == nil {
			return nil, fmt.Errorf("%w: empty fetchAllCdrs response", ErrUpstreamUnavailable)
		}

		return parsed.Data.FetchAllCdrs.CDRs, nil
	}

	return nil, ErrUpstreamUnavailable
}

type tokenResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
	TokenType   string `json:"token_type"`
}

func (c *Client) getToken(ctx context.Context, forceRefresh bool) (string, error) {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()

	if !forceRefresh && c.accessToken != "" && time.Now().Before(c.tokenExpiry) {
		return c.accessToken, nil
	}

	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {c.clientID},
		"client_secret": {c.clientSecret},
		"scope":         {cdrScope},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+tokenPath, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", mapNetErr(err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("%w: read token response: %v", ErrUpstreamUnavailable, err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: oauth token HTTP %d", ErrUpstreamUnavailable, resp.StatusCode)
	}

	var tr tokenResponse
	if err := json.Unmarshal(raw, &tr); err != nil || tr.AccessToken == "" {
		return "", fmt.Errorf("%w: invalid oauth token payload", ErrUpstreamUnavailable)
	}

	ttl := time.Duration(tr.ExpiresIn) * time.Second
	if ttl <= tokenRefreshSkew {
		ttl = 5 * time.Minute
	} else {
		ttl -= tokenRefreshSkew
	}

	c.accessToken = tr.AccessToken
	c.tokenExpiry = time.Now().Add(ttl)
	return c.accessToken, nil
}

func (c *Client) invalidateToken(badToken string) {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	if c.accessToken == badToken {
		c.accessToken = ""
		c.tokenExpiry = time.Time{}
	}
}

func mapNetErr(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %v", ErrUpstreamTimeout, err)
	}
	var netErr interface{ Timeout() bool }
	if errors.As(err, &netErr) && netErr.Timeout() {
		return fmt.Errorf("%w: %v", ErrUpstreamTimeout, err)
	}
	return fmt.Errorf("%w: %v", ErrUpstreamUnavailable, err)
}

func mapContextErr(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %v", ErrUpstreamTimeout, err)
	}
	return err
}
