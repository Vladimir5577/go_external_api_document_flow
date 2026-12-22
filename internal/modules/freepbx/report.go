package freepbx

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"go_external_api_document_flow/internal/dto"
)

const (
	DispositionAnswered = "ANSWERED"
	DispositionNoAnswer = "NO ANSWER"
)

// MetricGroup представляет тройку показателей (кол-во, макс. за день, сумм. длительность).
type MetricGroup struct {
	Count             int    `json:"count"`
	MaxPerDay         int    `json:"maxPerDay"`
	DurationSec       int    `json:"durationSec"`
	DurationFormatted string `json:"durationFormatted"`
}

// DailyMetrics представляет показатели подразделения за конкретный день.
type DailyMetrics struct {
	Date              string         `json:"date"`
	Total             int            `json:"total"`
	TotalDurationSec  int            `json:"totalDurationSec"`
	Answered          int            `json:"answered"`
	AnsweredDuration  int            `json:"answeredDurationSec"`
	NoAnswer          int            `json:"noAnswer"`
	NoAnswerDuration  int            `json:"noAnswerDurationSec"`
	ByDisposition     map[string]int `json:"byDisposition"`
}

// DepartmentReport представляет сводку по одному подразделению за период.
type DepartmentReport struct {
	Code          string         `json:"code"`
	Name          string         `json:"name"`
	Total         MetricGroup    `json:"total"`
	Answered      MetricGroup    `json:"answered"`
	NoAnswer      MetricGroup    `json:"noAnswer"`
	ByDisposition map[string]int `json:"byDisposition"`
	Daily         []DailyMetrics `json:"daily,omitempty"`
}

// ReportPeriod описывает запрошенный диапазон дат.
type ReportPeriod struct {
	DateFrom string `json:"dateFrom"`
	DateTo   string `json:"dateTo"`
}

// ReportMeta содержит метаданные формирования отчёта.
type ReportMeta struct {
	TotalCDRFetched int    `json:"totalCdrFetched"`
	DaysCount       int    `json:"daysCount"`
	Cached          bool   `json:"cached"`
	GeneratedAt     string `json:"generatedAt"`
}

// ReportSummary содержит суммарные итоги по всем подразделениям отчёта.
type ReportSummary struct {
	Total         MetricGroup    `json:"total"`
	Answered      MetricGroup    `json:"answered"`
	NoAnswer      MetricGroup    `json:"noAnswer"`
	ByDisposition map[string]int `json:"byDisposition"`
}

// ReportResponse — тело JSON-ответа GET /freepbx/report.
type ReportResponse struct {
	Period        ReportPeriod       `json:"period"`
	Meta          ReportMeta         `json:"meta"`
	Departments   []DepartmentReport `json:"departments"`
	Summary       ReportSummary      `json:"summary"`
	FormattedText string             `json:"formattedText"`
}

// CallRecordDTO — одна строка распечатки звонков за день.
type CallRecordDTO struct {
	UniqueID          string `json:"uniqueid"`
	LinkedID          string `json:"linkedid"`
	CallDate          string `json:"calldate"`
	Src               string `json:"src"`
	Dst               string `json:"dst"`
	Disposition       string `json:"disposition"`
	DurationSec       int    `json:"durationSec"`
	DurationFormatted string `json:"durationFormatted"`
	Billsec           int    `json:"billsec"`
	BillsecFormatted  string `json:"billsecFormatted"`
	HasRecording      bool   `json:"hasRecording"`
	AudioURL          string `json:"audioUrl,omitempty"`
}

// CallerSummary — сгруппированная строка по одному уникальному звонящему (groupBy=caller).
type CallerSummary struct {
	Src               string         `json:"src"`
	Total             int            `json:"total"`
	Answered          int            `json:"answered"`
	NoAnswer          int            `json:"noAnswer"`
	ByDisposition     map[string]int `json:"byDisposition"`
	TotalDurationSec  int            `json:"totalDurationSec"`
	DurationFormatted string         `json:"durationFormatted"`
	TotalBillsec      int            `json:"totalBillsec"`
	BillsecFormatted  string         `json:"billsecFormatted"`
	FirstCall         string         `json:"firstCall"`
	LastCall          string         `json:"lastCall"`
	HasRecording      bool           `json:"hasRecording"`
}

// RecordsSummary содержит дневные итоги по отфильтрованной распечатке.
type RecordsSummary struct {
	Total                 int            `json:"total"`
	Answered              int            `json:"answered"`
	NoAnswer              int            `json:"noAnswer"`
	ByDisposition         map[string]int `json:"byDisposition"`
	UniqueCallers         int            `json:"uniqueCallers"`
	TotalDurationSec      int            `json:"totalDurationSec"`
	TotalDurationFormat   string         `json:"totalDurationFormatted"`
	TotalBillsec          int            `json:"totalBillsec"`
	TotalBillsecFormat    string         `json:"totalBillsecFormatted"`
}

// RecordsResponse — тело JSON-ответа GET /freepbx/records.
type RecordsResponse struct {
	Date           string          `json:"date"`
	Number         string          `json:"number"`
	DepartmentName string          `json:"departmentName"`
	GroupBy        string          `json:"groupBy,omitempty"`
	Cached         bool            `json:"cached"`
	Total          int             `json:"total"`
	Truncated      bool            `json:"truncated"`
	Summary        RecordsSummary  `json:"summary"`
	Items          []CallRecordDTO `json:"items,omitempty"`
	Callers        []CallerSummary `json:"callers,omitempty"`
}

// RecordsFilter описывает параметры фильтрации распечатки за день.
type RecordsFilter struct {
	Dispositions map[string]struct{}
	SrcContains  string
	GroupBy      string
	MaxRecords   int
}

// FormatDuration форматирует секунды в MM:SS в общих минутах (например 04:02, 63:23, 1194:15),
// без перевода в часы — точно как в отчётах FreePBX и образцах Снежаны.
func FormatDuration(sec int) string {
	if sec < 0 {
		sec = 0
	}
	m := sec / 60
	s := sec % 60
	return fmt.Sprintf("%02d:%02d", m, s)
}

// AggregateDay агрегирует сырые CDR-записи одного дня по точному номеру получателя dst.
func AggregateDay(date string, records []CDRRecord, fetchedAt time.Time) *DayAgg {
	byDst := make(map[string]*DayBucket)
	for _, r := range records {
		dst := r.Dst
		if dst == "" {
			continue
		}
		bucket, ok := byDst[dst]
		if !ok {
			bucket = &DayBucket{
				ByDisposition: make(map[string]int),
			}
			byDst[dst] = bucket
		}

		dur := r.Duration
		if dur < 0 {
			dur = 0
		}
		disp := strings.TrimSpace(r.Disposition)
		if disp == "" {
			disp = "UNKNOWN"
		}

		bucket.TotalCount++
		bucket.TotalDuration += dur
		bucket.ByDisposition[disp]++

		switch disp {
		case DispositionAnswered:
			bucket.AnsweredCount++
			bucket.AnsweredDuration += dur
		case DispositionNoAnswer:
			bucket.NoAnswerCount++
			bucket.NoAnswerDuration += dur
		}
	}

	return &DayAgg{
		Date:      date,
		TotalCDRs: len(records),
		ByDst:     byDst,
		FetchedAt: fetchedAt,
	}
}

// BuildReport собирает сводный отчёт за период dateFrom..dateTo по целевым подразделениям.
func BuildReport(
	dateFrom, dateTo string,
	allDates []string,
	dayAggs map[string]*DayAgg,
	targets []Department,
	includeDaily bool,
	cached bool,
	now time.Time,
) ReportResponse {
	totalCDRs := 0
	for _, agg := range dayAggs {
		if agg != nil {
			totalCDRs += agg.TotalCDRs
		}
	}

	deptReports := make([]DepartmentReport, 0, len(targets))

	// Для сводного summary считаем суммарные дневные максимумы по выбранным подразделениям.
	sumDayTotal := make(map[string]int, len(allDates))
	sumDayAns := make(map[string]int, len(allDates))
	sumDayNoAns := make(map[string]int, len(allDates))
	summaryDisp := make(map[string]int)
	var sumTotalCnt, sumTotalDur, sumAnsCnt, sumAnsDur, sumNoAnsCnt, sumNoAnsDur int

	for _, dept := range targets {
		var (
			totalCnt, totalMax, totalDur     int
			ansCnt, ansMax, ansDur           int
			noAnsCnt, noAnsMax, noAnsDur     int
			byDisp                           = make(map[string]int)
			daily                            []DailyMetrics
		)
		if includeDaily {
			daily = make([]DailyMetrics, 0, len(allDates))
		}

		for _, day := range allDates {
			var b *DayBucket
			if agg := dayAggs[day]; agg != nil {
				b = agg.ByDst[dept.Code]
			}

			if b != nil {
				totalCnt += b.TotalCount
				totalDur += b.TotalDuration
				if b.TotalCount > totalMax {
					totalMax = b.TotalCount
				}

				ansCnt += b.AnsweredCount
				ansDur += b.AnsweredDuration
				if b.AnsweredCount > ansMax {
					ansMax = b.AnsweredCount
				}

				noAnsCnt += b.NoAnswerCount
				noAnsDur += b.NoAnswerDuration
				if b.NoAnswerCount > noAnsMax {
					noAnsMax = b.NoAnswerCount
				}

				sumDayTotal[day] += b.TotalCount
				sumDayAns[day] += b.AnsweredCount
				sumDayNoAns[day] += b.NoAnswerCount

				for d, cnt := range b.ByDisposition {
					byDisp[d] += cnt
					summaryDisp[d] += cnt
				}
			}

			if includeDaily {
				dm := DailyMetrics{
					Date:          day,
					ByDisposition: map[string]int{},
				}
				if b != nil {
					dm.Total = b.TotalCount
					dm.TotalDurationSec = b.TotalDuration
					dm.Answered = b.AnsweredCount
					dm.AnsweredDuration = b.AnsweredDuration
					dm.NoAnswer = b.NoAnswerCount
					dm.NoAnswerDuration = b.NoAnswerDuration
					for d, cnt := range b.ByDisposition {
						dm.ByDisposition[d] = cnt
					}
				}
				daily = append(daily, dm)
			}
		}

		sumTotalCnt += totalCnt
		sumTotalDur += totalDur
		sumAnsCnt += ansCnt
		sumAnsDur += ansDur
		sumNoAnsCnt += noAnsCnt
		sumNoAnsDur += noAnsDur

		deptReports = append(deptReports, DepartmentReport{
			Code: dept.Code,
			Name: dept.Name,
			Total: MetricGroup{
				Count:             totalCnt,
				MaxPerDay:         totalMax,
				DurationSec:       totalDur,
				DurationFormatted: FormatDuration(totalDur),
			},
			Answered: MetricGroup{
				Count:             ansCnt,
				MaxPerDay:         ansMax,
				DurationSec:       ansDur,
				DurationFormatted: FormatDuration(ansDur),
			},
			NoAnswer: MetricGroup{
				Count:             noAnsCnt,
				MaxPerDay:         noAnsMax,
				DurationSec:       noAnsDur,
				DurationFormatted: FormatDuration(noAnsDur),
			},
			ByDisposition: byDisp,
			Daily:         daily,
		})
	}

	resp := ReportResponse{
		Period: ReportPeriod{
			DateFrom: dateFrom,
			DateTo:   dateTo,
		},
		Meta: ReportMeta{
			TotalCDRFetched: totalCDRs,
			DaysCount:       len(allDates),
			Cached:          cached,
			GeneratedAt:     now.Format(time.RFC3339),
		},
		Departments: deptReports,
		Summary: ReportSummary{
			Total: MetricGroup{
				Count:             sumTotalCnt,
				MaxPerDay:         maxMapVal(sumDayTotal),
				DurationSec:       sumTotalDur,
				DurationFormatted: FormatDuration(sumTotalDur),
			},
			Answered: MetricGroup{
				Count:             sumAnsCnt,
				MaxPerDay:         maxMapVal(sumDayAns),
				DurationSec:       sumAnsDur,
				DurationFormatted: FormatDuration(sumAnsDur),
			},
			NoAnswer: MetricGroup{
				Count:             sumNoAnsCnt,
				MaxPerDay:         maxMapVal(sumDayNoAns),
				DurationSec:       sumNoAnsDur,
				DurationFormatted: FormatDuration(sumNoAnsDur),
			},
			ByDisposition: summaryDisp,
		},
	}

	resp.FormattedText = FormatReportText(resp)
	return resp
}

func maxMapVal(m map[string]int) int {
	best := 0
	for _, v := range m {
		if v > best {
			best = v
		}
	}
	return best
}

// FormatReportText формирует готовый текст отчёта в формате образцов Снежаны.
func FormatReportText(r ReportResponse) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Статистика с %s по %s\n", formatRuDate(r.Period.DateFrom), formatRuDate(r.Period.DateTo))

	for _, d := range r.Departments {
		b.WriteByte('\n')
		if d.Name != "" {
			fmt.Fprintf(&b, "%s (%s)\n", d.Name, d.Code)
		} else {
			fmt.Fprintf(&b, "(%s)\n", d.Code)
		}
		writeMetricLine(&b, "Всего звонков", d.Total)
		writeMetricLine(&b, "Отвечено", d.Answered)
		writeMetricLine(&b, "Без ответа", d.NoAnswer)
	}

	return strings.TrimRight(b.String(), "\n")
}

func writeMetricLine(b *strings.Builder, label string, m MetricGroup) {
	if m.Count == 0 {
		fmt.Fprintf(b, "%s: 0\n", label)
		return
	}
	fmt.Fprintf(b, "%s: %d / Максимально звонков: %d / Суммарная продолжительность: %s\n",
		label, m.Count, m.MaxPerDay, m.DurationFormatted)
}

func formatRuDate(iso string) string {
	t, err := time.Parse("2006-01-02", iso)
	if err != nil {
		return iso
	}
	return t.Format("02.01.2006")
}

// BuildRecords формирует распечатку звонков за один день по одному номеру dst.
func BuildRecords(
	date, number, deptName string,
	raw []CDRRecord,
	filter RecordsFilter,
	cached bool,
) RecordsResponse {
	srcNeedle := strings.ToLower(strings.TrimSpace(filter.SrcContains))
	limit := filter.MaxRecords
	if limit <= 0 {
		limit = maxRecordsResponse
	}

	filtered := make([]CDRRecord, 0)
	byDisp := make(map[string]int)
	uniqueCallers := make(map[string]struct{})
	var answeredCnt, noAnswerCnt, totalDur, totalBill int

	for _, r := range raw {
		// Строгое равенство dst == number (чтобы vms251 и т.п. не попадали в 251).
		if r.Dst != number {
			continue
		}

		disp := strings.TrimSpace(r.Disposition)
		if disp == "" {
			disp = "UNKNOWN"
		}
		if len(filter.Dispositions) > 0 {
			if _, ok := filter.Dispositions[strings.ToUpper(disp)]; !ok {
				continue
			}
		}
		if srcNeedle != "" && !strings.Contains(strings.ToLower(r.Src), srcNeedle) {
			continue
		}

		dur := r.Duration
		if dur < 0 {
			dur = 0
		}
		bill := r.Billsec
		if bill < 0 {
			bill = 0
		}

		filtered = append(filtered, r)
		byDisp[disp]++
		if disp == DispositionAnswered {
			answeredCnt++
		} else if disp == DispositionNoAnswer {
			noAnswerCnt++
		}
		totalDur += dur
		totalBill += bill
		if r.Src != "" {
			uniqueCallers[r.Src] = struct{}{}
		}
	}

	// Сортируем свежие сверху (по calldate DESC, при равенстве по uniqueid DESC).
	sort.SliceStable(filtered, func(i, j int) bool {
		if filtered[i].CallDate != filtered[j].CallDate {
			return filtered[i].CallDate > filtered[j].CallDate
		}
		return filtered[i].UniqueID > filtered[j].UniqueID
	})

	resp := RecordsResponse{
		Date:           date,
		Number:         number,
		DepartmentName: deptName,
		GroupBy:        filter.GroupBy,
		Cached:         cached,
		Total:          len(filtered),
		Summary: RecordsSummary{
			Total:               len(filtered),
			Answered:            answeredCnt,
			NoAnswer:            noAnswerCnt,
			ByDisposition:       byDisp,
			UniqueCallers:       len(uniqueCallers),
			TotalDurationSec:    totalDur,
			TotalDurationFormat: FormatDuration(totalDur),
			TotalBillsec:        totalBill,
			TotalBillsecFormat:  FormatDuration(totalBill),
		},
	}

	if filter.GroupBy == "caller" {
		callers := groupRecordsByCaller(filtered)
		if len(callers) > limit {
			resp.Truncated = true
			callers = callers[:limit]
		}
		resp.Callers = callers
		return resp
	}

	truncated := false
	slice := filtered
	if len(slice) > limit {
		truncated = true
		slice = slice[:limit]
	}

	items := make([]CallRecordDTO, 0, len(slice))
	for _, r := range slice {
		dur := r.Duration
		if dur < 0 {
			dur = 0
		}
		bill := r.Billsec
		if bill < 0 {
			bill = 0
		}
		hasRec := strings.TrimSpace(r.RecordingFile) != "" && r.UniqueID != ""
		audioURL := ""
		if hasRec {
			audioURL = fmt.Sprintf("%s/freepbx/records/%s/audio?ext=%s",
				dto.APIPrefix, url.PathEscape(r.UniqueID), url.QueryEscape(r.Dst))
		}
		items = append(items, CallRecordDTO{
			UniqueID:          r.UniqueID,
			LinkedID:          r.LinkedID,
			CallDate:          r.CallDate,
			Src:               r.Src,
			Dst:               r.Dst,
			Disposition:       r.Disposition,
			DurationSec:       dur,
			DurationFormatted: FormatDuration(dur),
			Billsec:           bill,
			BillsecFormatted:  FormatDuration(bill),
			HasRecording:      hasRec,
			AudioURL:          audioURL,
		})
	}

	resp.Truncated = truncated
	resp.Items = items
	return resp
}

func groupRecordsByCaller(records []CDRRecord) []CallerSummary {
	bySrc := make(map[string]*CallerSummary)
	for _, r := range records {
		src := r.Src
		cs, ok := bySrc[src]
		if !ok {
			cs = &CallerSummary{
				Src:           src,
				ByDisposition: make(map[string]int),
				FirstCall:     r.CallDate,
				LastCall:      r.CallDate,
			}
			bySrc[src] = cs
		}

		dur := r.Duration
		if dur < 0 {
			dur = 0
		}
		bill := r.Billsec
		if bill < 0 {
			bill = 0
		}
		disp := strings.TrimSpace(r.Disposition)
		if disp == "" {
			disp = "UNKNOWN"
		}

		cs.Total++
		cs.ByDisposition[disp]++
		if disp == DispositionAnswered {
			cs.Answered++
		} else if disp == DispositionNoAnswer {
			cs.NoAnswer++
		}
		cs.TotalDurationSec += dur
		cs.TotalBillsec += bill
		if r.CallDate != "" {
			if cs.FirstCall == "" || r.CallDate < cs.FirstCall {
				cs.FirstCall = r.CallDate
			}
			if cs.LastCall == "" || r.CallDate > cs.LastCall {
				cs.LastCall = r.CallDate
			}
		}
		if strings.TrimSpace(r.RecordingFile) != "" {
			cs.HasRecording = true
		}
	}

	out := make([]CallerSummary, 0, len(bySrc))
	for _, cs := range bySrc {
		cs.DurationFormatted = FormatDuration(cs.TotalDurationSec)
		cs.BillsecFormatted = FormatDuration(cs.TotalBillsec)
		out = append(out, *cs)
	}

	// Сначала те, кто звонил чаще, при равенстве — более свежие.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Total != out[j].Total {
			return out[i].Total > out[j].Total
		}
		if out[i].LastCall != out[j].LastCall {
			return out[i].LastCall > out[j].LastCall
		}
		return out[i].Src < out[j].Src
	})

	return out
}

// FormatRecordsCSV формирует CSV с UTF-8 BOM и разделителем ';' для корректного открытия в русском Excel.
func FormatRecordsCSV(resp RecordsResponse) []byte {
	var buf bytes.Buffer
	// UTF-8 BOM
	buf.Write([]byte{0xEF, 0xBB, 0xBF})

	w := csv.NewWriter(&buf)
	w.Comma = ';'

	if resp.GroupBy == "caller" {
		_ = w.Write([]string{
			"Номер звонящего",
			"Всего звонков",
			"Отвечено",
			"Без ответа",
			"Общая длительность",
			"Длительность разговора",
			"Первый звонок",
			"Последний звонок",
			"Есть запись",
		})
		for _, c := range resp.Callers {
			hasRec := "Нет"
			if c.HasRecording {
				hasRec = "Да"
			}
			_ = w.Write([]string{
				c.Src,
				strconv.Itoa(c.Total),
				strconv.Itoa(c.Answered),
				strconv.Itoa(c.NoAnswer),
				c.DurationFormatted,
				c.BillsecFormatted,
				c.FirstCall,
				c.LastCall,
				hasRec,
			})
		}
	} else {
		_ = w.Write([]string{
			"Дата и время",
			"Кто звонил",
			"Куда звонили",
			"Статус",
			"Длительность",
			"Разговор",
			"Есть запись",
			"UniqueID",
		})
		for _, item := range resp.Items {
			hasRec := "Нет"
			if item.HasRecording {
				hasRec = "Да"
			}
			_ = w.Write([]string{
				item.CallDate,
				item.Src,
				item.Dst,
				item.Disposition,
				item.DurationFormatted,
				item.BillsecFormatted,
				hasRec,
				item.UniqueID,
			})
		}
	}

	w.Flush()
	return buf.Bytes()
}
