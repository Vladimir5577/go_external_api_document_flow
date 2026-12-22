package freepbx

import (
	"container/list"
	"context"
	"sync"
	"time"
)

// DayBucket хранит агрегированные счётчики звонков по одному dst за один день.
type DayBucket struct {
	TotalCount       int
	TotalDuration    int
	AnsweredCount    int
	AnsweredDuration int
	NoAnswerCount    int
	NoAnswerDuration int
	ByDisposition    map[string]int
}

// DayAgg содержит агрегаты по всем номерам dst за один день.
type DayAgg struct {
	Date           string
	TotalCDRs      int
	ByDst          map[string]*DayBucket
	FetchedAt      time.Time
}

type cacheEntry[T any] struct {
	key       string
	value     T
	expiresAt time.Time
}

type lruCache[T any] struct {
	maxItems int
	ll       *list.List
	items    map[string]*list.Element
}

func newLRUCache[T any](maxItems int) *lruCache[T] {
	return &lruCache[T]{
		maxItems: maxItems,
		ll:       list.New(),
		items:    make(map[string]*list.Element, maxItems),
	}
}

func (c *lruCache[T]) get(key string, now time.Time) (T, bool) {
	var zero T
	elem, ok := c.items[key]
	if !ok {
		return zero, false
	}
	entry := elem.Value.(*cacheEntry[T])
	if now.After(entry.expiresAt) {
		c.ll.Remove(elem)
		delete(c.items, key)
		return zero, false
	}
	c.ll.MoveToFront(elem)
	return entry.value, true
}

func (c *lruCache[T]) set(key string, value T, ttl time.Duration, now time.Time) {
	if c.maxItems <= 0 {
		return
	}
	if elem, ok := c.items[key]; ok {
		entry := elem.Value.(*cacheEntry[T])
		entry.value = value
		entry.expiresAt = now.Add(ttl)
		c.ll.MoveToFront(elem)
		return
	}

	elem := c.ll.PushFront(&cacheEntry[T]{
		key:       key,
		value:     value,
		expiresAt: now.Add(ttl),
	})
	c.items[key] = elem

	for c.ll.Len() > c.maxItems {
		oldest := c.ll.Back()
		if oldest == nil {
			break
		}
		entry := oldest.Value.(*cacheEntry[T])
		delete(c.items, entry.key)
		c.ll.Remove(oldest)
	}
}

type inflightDay struct {
	done chan struct{}
	raw  []CDRRecord
	agg  *DayAgg
	err  error
}

// DayStore объединяет подневное кэширование (агрегаты и сырые записи отдельно)
// и дедупликацию одновременных запросов (singleflight) к FreePBX.
type DayStore struct {
	fetcher       CDRFetcher
	loc           *time.Location
	nowFn         func() time.Time
	pastTTL       time.Duration
	todayTTL      time.Duration
	fetchTimeout  time.Duration

	mu       sync.Mutex
	aggCache *lruCache[*DayAgg]
	rawCache *lruCache[[]CDRRecord]
	inflight map[string]*inflightDay
}

func NewDayStore(fetcher CDRFetcher, cfg Config) *DayStore {
	loc := cfg.Location
	if loc == nil {
		loc = time.UTC
	}
	timeout := cfg.RequestTimeout
	if timeout <= 0 {
		timeout = defaultTimeoutSeconds * time.Second
	}
	return &DayStore{
		fetcher:      fetcher,
		loc:          loc,
		nowFn:        time.Now,
		pastTTL:      cfg.PastCacheTTL,
		todayTTL:     cfg.TodayCacheTTL,
		fetchTimeout: timeout,
		aggCache:     newLRUCache[*DayAgg](cfg.MaxAggCacheDays),
		rawCache:     newLRUCache[[]CDRRecord](cfg.MaxRawCacheDays),
		inflight:     make(map[string]*inflightDay),
	}
}

// Today возвращает текущую дату YYYY-MM-DD в таймзоне АТС.
func (s *DayStore) Today() string {
	return s.nowFn().In(s.loc).Format("2006-01-02")
}

// GetDayAgg возвращает агрегаты по всем dst за указанный день и признак попадания в кэш.
func (s *DayStore) GetDayAgg(ctx context.Context, date string, refresh bool) (*DayAgg, bool, error) {
	if !refresh {
		s.mu.Lock()
		agg, ok := s.aggCache.get(date, s.nowFn())
		s.mu.Unlock()
		if ok {
			return agg, true, nil
		}
	}

	_, agg, err := s.fetchDayShared(ctx, date)
	if err != nil {
		return nil, false, err
	}
	return agg, false, nil
}

// GetDayRaw возвращает сырые CDR-записи за указанный день и признак попадания в кэш.
func (s *DayStore) GetDayRaw(ctx context.Context, date string, refresh bool) ([]CDRRecord, bool, error) {
	if !refresh {
		s.mu.Lock()
		raw, ok := s.rawCache.get(date, s.nowFn())
		s.mu.Unlock()
		if ok {
			return raw, true, nil
		}
	}

	raw, _, err := s.fetchDayShared(ctx, date)
	if err != nil {
		return nil, false, err
	}
	return raw, false, nil
}

// fetchDayShared дедуплицирует одновременные выгрузки одного и того же дня.
// Сама выгрузка выполняется в отдельном timeout-контексте, чтобы отмена одного
// клиента не роняла запрос другого, ждущего тот же день.
func (s *DayStore) fetchDayShared(ctx context.Context, date string) ([]CDRRecord, *DayAgg, error) {
	s.mu.Lock()
	if call, exists := s.inflight[date]; exists {
		s.mu.Unlock()
		select {
		case <-call.done:
			return call.raw, call.agg, call.err
		case <-ctx.Done():
			return nil, nil, mapContextErr(ctx.Err())
		}
	}

	call := &inflightDay{done: make(chan struct{})}
	s.inflight[date] = call
	s.mu.Unlock()

	go func() {
		fetchCtx, cancel := context.WithTimeout(context.Background(), s.fetchTimeout)
		defer cancel()

		raw, err := s.fetcher.FetchDayCDRs(fetchCtx, date)
		var agg *DayAgg
		if err == nil {
			now := s.nowFn()
			agg = AggregateDay(date, raw, now)
			ttl := s.ttlForDate(date, now)

			s.mu.Lock()
			s.aggCache.set(date, agg, ttl, now)
			s.rawCache.set(date, raw, ttl, now)
			delete(s.inflight, date)
			s.mu.Unlock()
		} else {
			// Ошибки не кэшируем.
			s.mu.Lock()
			delete(s.inflight, date)
			s.mu.Unlock()
		}

		call.raw = raw
		call.agg = agg
		call.err = err
		close(call.done)
	}()

	select {
	case <-call.done:
		return call.raw, call.agg, call.err
	case <-ctx.Done():
		return nil, nil, mapContextErr(ctx.Err())
	}
}

func (s *DayStore) ttlForDate(date string, now time.Time) time.Duration {
	today := now.In(s.loc).Format("2006-01-02")
	if date < today {
		return s.pastTTL
	}
	return s.todayTTL
}
