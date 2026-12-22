package freepbx

import (
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"time"

	"go_external_api_document_flow/internal/config"
)

const (
	defaultTLSServerName  = "sangoma-freepbx-12-10-0-2504-2.internal"
	defaultUCPUsername    = "crm-recordings"
	defaultPageSize       = 2000
	defaultMaxPages       = 50
	defaultMaxRangeDays   = 31
	defaultTimeoutSeconds = 90
	defaultMaxConcurrent  = 2
	defaultAudioConcur    = 4
	defaultPastCacheTTL   = 12 * time.Hour
	defaultTodayCacheTTL  = 3 * time.Minute
	defaultMaxAggDays     = 60
	defaultMaxRawDays     = 10
	maxRecordsResponse    = 5000
)

// Department описывает подразделение и его внутренний номер (dst) в FreePBX.
type Department struct {
	Code string `json:"code"`
	Name string `json:"name"`
}

// Config содержит настройки модуля FreePBX (читаются из переменных окружения).
type Config struct {
	BaseURL               string
	ClientID              string
	ClientSecret          string
	UCPUsername           string
	UCPPassword           string
	CACertPath            string
	TLSServerName         string
	TLSInsecureSkipVerify bool

	PageSize          int
	MaxPages          int
	MaxRangeDays      int
	RequestTimeout    time.Duration
	MaxConcurrent     int
	MaxAudioConcur    int
	PastCacheTTL      time.Duration
	TodayCacheTTL     time.Duration
	MaxAggCacheDays   int
	MaxRawCacheDays   int
	DepartmentsFile   string
	Departments       []Department
	Location          *time.Location
}

// DefaultDepartments возвращает дефолтный список 9 подразделений для отчётов.
func DefaultDepartments() []Department {
	return []Department{
		{Code: "100", Name: "Отдел обращений"},
		{Code: "099", Name: "Абонентский отдел"},
		{Code: "151", Name: "Донецкий филиал"},
		{Code: "251", Name: "Макеевский филиал"},
		{Code: "351", Name: "Шахтёрский филиал"},
		{Code: "451", Name: "Мариупольский филиал"},
		{Code: "551", Name: "Енакиевский филиал"},
		{Code: "651", Name: "Горловский филиал"},
		{Code: "851", Name: "Ясиноватая"},
	}
}

func loadConfig(loc *time.Location) Config {
	if loc == nil {
		loc = time.UTC
	}

	caPath := strings.TrimSpace(config.GetEnv("FREEPBX_CA_CERT_PATH", ""))
	// По умолчанию: если путь к сертификату не задан — разрешаем самоподписанный TLS,
	// если путь задан — проверяем сертификат строго. Явное значение в env имеет приоритет.
	insecureDefault := caPath == ""
	insecure := getEnvAsBool("FREEPBX_TLS_INSECURE_SKIP_VERIFY", insecureDefault)

	cfg := Config{
		BaseURL:               strings.TrimRight(strings.TrimSpace(config.GetEnv("FREEPBX_BASE_URL", "")), "/"),
		ClientID:              strings.TrimSpace(config.GetEnv("FREEPBX_CLIENT_ID", "")),
		ClientSecret:          strings.TrimSpace(config.GetEnv("FREEPBX_CLIENT_SECRET", "")),
		UCPUsername:           strings.TrimSpace(config.GetEnv("FREEPBX_UCP_USERNAME", defaultUCPUsername)),
		UCPPassword:           config.GetEnv("FREEPBX_UCP_PASSWORD", ""),
		CACertPath:            caPath,
		TLSServerName:         strings.TrimSpace(config.GetEnv("FREEPBX_TLS_SERVER_NAME", defaultTLSServerName)),
		TLSInsecureSkipVerify: insecure,

		PageSize:        positiveOr(config.GetEnvAsInt("FREEPBX_PAGE_SIZE", defaultPageSize), defaultPageSize),
		MaxPages:        positiveOr(config.GetEnvAsInt("FREEPBX_MAX_PAGES", defaultMaxPages), defaultMaxPages),
		MaxRangeDays:    positiveOr(config.GetEnvAsInt("FREEPBX_MAX_RANGE_DAYS", defaultMaxRangeDays), defaultMaxRangeDays),
		RequestTimeout:  time.Duration(positiveOr(config.GetEnvAsInt("FREEPBX_TIMEOUT_SECONDS", defaultTimeoutSeconds), defaultTimeoutSeconds)) * time.Second,
		MaxConcurrent:   positiveOr(config.GetEnvAsInt("FREEPBX_MAX_CONCURRENT_REQUESTS", defaultMaxConcurrent), defaultMaxConcurrent),
		MaxAudioConcur:  positiveOr(config.GetEnvAsInt("FREEPBX_MAX_AUDIO_CONCURRENT", defaultAudioConcur), defaultAudioConcur),
		PastCacheTTL:    defaultPastCacheTTL,
		TodayCacheTTL:   defaultTodayCacheTTL,
		MaxAggCacheDays: defaultMaxAggDays,
		MaxRawCacheDays: defaultMaxRawDays,
		DepartmentsFile: strings.TrimSpace(config.GetEnv("FREEPBX_DEPARTMENTS_FILE", "")),
		Location:        loc,
	}

	cfg.Departments = loadDepartments(cfg.DepartmentsFile)
	return cfg
}

func (c Config) cdrConfigured() bool {
	return c.BaseURL != "" && c.ClientID != "" && c.ClientSecret != ""
}

func (c Config) ucpConfigured() bool {
	return c.BaseURL != "" && c.UCPUsername != "" && c.UCPPassword != ""
}

func loadDepartments(filePath string) []Department {
	if filePath == "" {
		return DefaultDepartments()
	}

	raw, err := os.ReadFile(filePath)
	if err != nil {
		slog.Warn("Не удалось прочитать FREEPBX_DEPARTMENTS_FILE, используется дефолтный список", "path", filePath, "error", err)
		return DefaultDepartments()
	}

	var list []Department
	if err := json.Unmarshal(raw, &list); err != nil || len(list) == 0 {
		slog.Warn("Некорректный формат FREEPBX_DEPARTMENTS_FILE, используется дефолтный список", "path", filePath, "error", err)
		return DefaultDepartments()
	}

	clean := make([]Department, 0, len(list))
	seen := make(map[string]struct{}, len(list))
	for _, d := range list {
		code := strings.TrimSpace(d.Code)
		if code == "" {
			continue
		}
		if _, dup := seen[code]; dup {
			continue
		}
		seen[code] = struct{}{}
		clean = append(clean, Department{Code: code, Name: strings.TrimSpace(d.Name)})
	}
	if len(clean) == 0 {
		return DefaultDepartments()
	}
	return clean
}

func getEnvAsBool(key string, fallback bool) bool {
	val, exists := os.LookupEnv(key)
	if !exists {
		return fallback
	}
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func positiveOr(val, fallback int) int {
	if val <= 0 {
		return fallback
	}
	return val
}
