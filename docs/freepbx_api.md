# API статистики звонков FreePBX

Модуль работает с АТС FreePBX **строго в режиме чтения**:
- история звонков (CDR) выгружается через OAuth2 + GraphQL API (`scope=gql:cdr:read`);
- аудиозаписи разговоров (`.wav`) скачиваются через UCP под выделенным пользователем `crm-recordings` с правами только на чтение и скачивание по разрешённым номерам.

Все расчёты статистики выполняются на стороне сервиса, настройки и данные АТС не изменяются.

Базовый префикс:

```text
/spa/api/external-api/freepbx
```

## Доступ

JWT портала (`Authorization: Bearer $JWT`) и роль `ROLE_CITIZEN_APPEAL`.

| Роль | Как получает доступ |
|---|---|
| `ROLE_CITIZEN_APPEAL` | напрямую |
| `ROLE_ANALYTIC` | наследует `ROLE_CITIZEN_APPEAL` |
| `ROLE_ADMIN` | наследует `ROLE_ANALYTIC` |

Остальные роли получают `403 {"error":"forbidden","code":"forbidden"}`.

## Конфигурация (`.env`)

```env
FREEPBX_BASE_URL=https://192.168.31.2
FREEPBX_CLIENT_ID=...
FREEPBX_CLIENT_SECRET=...

FREEPBX_UCP_USERNAME=crm-recordings
FREEPBX_UCP_PASSWORD=...

# Самоподписанный сертификат АТС:
# - По умолчанию (если FREEPBX_CA_CERT_PATH пуст) проверка отключена.
# - Для строгой проверки укажите путь к PEM-сертификату FreePBX и ServerName.
FREEPBX_CA_CERT_PATH=
FREEPBX_TLS_SERVER_NAME=sangoma-freepbx-12-10-0-2504-2.internal
FREEPBX_TLS_INSECURE_SKIP_VERIFY=true

FREEPBX_PAGE_SIZE=2000
FREEPBX_MAX_PAGES=50
FREEPBX_MAX_RANGE_DAYS=31
FREEPBX_TIMEOUT_SECONDS=90
FREEPBX_MAX_CONCURRENT_REQUESTS=2
FREEPBX_MAX_AUDIO_CONCURRENT=4
FREEPBX_DEPARTMENTS_FILE=
```

Если переменные `FREEPBX_*` не заданы, остальные модули сервиса продолжают работать штатно: `/departments` отвечает `200`, а `/report`, `/records` и `/audio` отвечают `503`.

---

## 1. GET `/departments`

Справочник подразделений по умолчанию (9 номеров либо список из `FREEPBX_DEPARTMENTS_FILE`). Работает без обращения к АТС.

Query-параметров нет.

### Пример запроса

```bash
curl -H "Authorization: Bearer $JWT" \
  "http://localhost:8081/spa/api/external-api/freepbx/departments"
```

### Пример ответа (`200 OK`)

```json
{
  "items": [
    { "code": "100", "name": "Отдел обращений" },
    { "code": "099", "name": "Абонентский отдел" },
    { "code": "151", "name": "Донецкий филиал" },
    { "code": "251", "name": "Макеевский филиал" },
    { "code": "351", "name": "Шахтёрский филиал" },
    { "code": "451", "name": "Мариупольский филиал" },
    { "code": "551", "name": "Енакиевский филиал" },
    { "code": "651", "name": "Горловский филиал" },
    { "code": "851", "name": "Ясиноватая" }
  ]
}
```

| Поле | Тип | Значение |
|---|---|---|
| `items[].code` | string | внутренний номер `dst` в FreePBX (ведущий ноль, как у `"099"`, сохраняется) |
| `items[].name` | string | отображаемое название подразделения |

---

## 2. GET `/report`

Сводный отчёт по подразделениям за выбранный период. Выгрузка и кэширование выполняются **подневно**: прошлые дни кэшируются на 12 часов, текущий день — на 3 минуты (в таймзоне `APP_TIMEZONE`, по умолчанию `Europe/Moscow`), одновременные запросы одного и того же дня схлопываются через `singleflight`.

### Все query-параметры

| Параметр | Обязательный | По умолчанию | Допустимые значения / формат | Назначение |
|---|---|---|---|---|
| `dateFrom` | **да** | — | `YYYY-MM-DD` (напр. `2026-10-26`) | Начало периода включительно |
| `dateTo` | **да** | — | `YYYY-MM-DD` (напр. `2026-10-30`) | Конец периода включительно. Макс. длина диапазона — `FREEPBX_MAX_RANGE_DAYS` (по умолчанию 31 день). Будущие дни на АТС не запрашиваются и дают нули |
| `numbers` | нет | все 9 подразделений | через запятую (`100,099,151`) **или** повторяющимся параметром (`numbers=100&numbers=099`); макс. 100 шт. | Список номеров `dst`. Порядок в ответе совпадает с переданным; дубликаты убираются; номера без звонков возвращаются с нулями |
| `format` | нет | `json` | `json`, `text` | `json` — структурированные данные + поле `formattedText`; `text` — чистый `text/plain` в формате отчётов Снежаны |
| `includeDaily` | нет | `false` | `true`, `1`, `yes` / `false`, `0` | Если `true`, добавляет в каждое подразделение массив `daily[]` с разбивкой по каждому дню периода (для графиков и перехода в распечатку конкретного дня) |
| `refresh` | нет | `false` | `true`, `1`, `yes` / `false`, `0` | Если `true`, обходит кэш и перевыгружает дни заново с FreePBX (полезно для сегодняшнего дня) |

### Пример 2.1 — базовый JSON-отчёт по всем 9 подразделениям

```bash
curl -H "Authorization: Bearer $JWT" \
  "http://localhost:8081/spa/api/external-api/freepbx/report?dateFrom=2026-10-26&dateTo=2026-10-30"
```

```json
{
  "period": {
    "dateFrom": "2026-10-26",
    "dateTo": "2026-10-30"
  },
  "meta": {
    "totalCdrFetched": 7528,
    "daysCount": 5,
    "cached": false,
    "generatedAt": "2026-12-22T10:00:00+03:00"
  },
  "departments": [
    {
      "code": "100",
      "name": "Отдел обращений",
      "total": {
        "count": 38,
        "maxPerDay": 17,
        "durationSec": 3803,
        "durationFormatted": "63:23"
      },
      "answered": {
        "count": 18,
        "maxPerDay": 8,
        "durationSec": 2606,
        "durationFormatted": "43:26"
      },
      "noAnswer": {
        "count": 18,
        "maxPerDay": 7,
        "durationSec": 905,
        "durationFormatted": "15:05"
      },
      "byDisposition": {
        "ANSWERED": 18,
        "BUSY": 2,
        "NO ANSWER": 18
      }
    },
    {
      "code": "851",
      "name": "Ясиноватая",
      "total": {
        "count": 12,
        "maxPerDay": 4,
        "durationSec": 3166,
        "durationFormatted": "52:46"
      },
      "answered": {
        "count": 12,
        "maxPerDay": 4,
        "durationSec": 3166,
        "durationFormatted": "52:46"
      },
      "noAnswer": {
        "count": 0,
        "maxPerDay": 0,
        "durationSec": 0,
        "durationFormatted": "00:00"
      },
      "byDisposition": {
        "ANSWERED": 12
      }
    }
  ],
  "summary": {
    "total": {
      "count": 50,
      "maxPerDay": 21,
      "durationSec": 6969,
      "durationFormatted": "116:09"
    },
    "answered": {
      "count": 30,
      "maxPerDay": 12,
      "durationSec": 5772,
      "durationFormatted": "96:12"
    },
    "noAnswer": {
      "count": 18,
      "maxPerDay": 7,
      "durationSec": 905,
      "durationFormatted": "15:05"
    },
    "byDisposition": {
      "ANSWERED": 30,
      "BUSY": 2,
      "NO ANSWER": 18
    }
  },
  "formattedText": "Статистика с 26.10.2026 по 30.10.2026\n\nОтдел обращений (100)\nВсего звонков: 38 / Максимально звонков: 17 / Суммарная продолжительность: 63:23\nОтвечено: 18 / Максимально звонков: 8 / Суммарная продолжительность: 43:26\nБез ответа: 18 / Максимально звонков: 7 / Суммарная продолжительность: 15:05\n\nЯсиноватая (851)\nВсего звонков: 12 / Максимально звонков: 4 / Суммарная продолжительность: 52:46\nОтвечено: 12 / Максимально звонков: 4 / Суммарная продолжительность: 52:46\nБез ответа: 0"
}
```

### Пример 2.2 — выбранные подразделения + разбивка по дням (`numbers` + `includeDaily=true`)

```bash
curl -H "Authorization: Bearer $JWT" \
  "http://localhost:8081/spa/api/external-api/freepbx/report?dateFrom=2026-10-26&dateTo=2026-10-27&numbers=100,099&includeDaily=true"
```

```json
{
  "period": { "dateFrom": "2026-10-26", "dateTo": "2026-10-27" },
  "meta": {
    "totalCdrFetched": 3120,
    "daysCount": 2,
    "cached": true,
    "generatedAt": "2026-12-22T10:02:11+03:00"
  },
  "departments": [
    {
      "code": "100",
      "name": "Отдел обращений",
      "total":    { "count": 7, "maxPerDay": 4, "durationSec": 265, "durationFormatted": "04:25" },
      "answered": { "count": 3, "maxPerDay": 2, "durationSec": 170, "durationFormatted": "02:50" },
      "noAnswer": { "count": 3, "maxPerDay": 2, "durationSec": 75,  "durationFormatted": "01:15" },
      "byDisposition": { "ANSWERED": 3, "BUSY": 1, "NO ANSWER": 3 },
      "daily": [
        {
          "date": "2026-10-26",
          "total": 3,
          "totalDurationSec": 170,
          "answered": 1,
          "answeredDurationSec": 100,
          "noAnswer": 1,
          "noAnswerDurationSec": 50,
          "byDisposition": { "ANSWERED": 1, "BUSY": 1, "NO ANSWER": 1 }
        },
        {
          "date": "2026-10-27",
          "total": 4,
          "totalDurationSec": 95,
          "answered": 2,
          "answeredDurationSec": 70,
          "noAnswer": 2,
          "noAnswerDurationSec": 25,
          "byDisposition": { "ANSWERED": 2, "NO ANSWER": 2 }
        }
      ]
    },
    {
      "code": "099",
      "name": "Абонентский отдел",
      "total":    { "count": 1, "maxPerDay": 1, "durationSec": 65, "durationFormatted": "01:05" },
      "answered": { "count": 1, "maxPerDay": 1, "durationSec": 65, "durationFormatted": "01:05" },
      "noAnswer": { "count": 0, "maxPerDay": 0, "durationSec": 0,  "durationFormatted": "00:00" },
      "byDisposition": { "ANSWERED": 1 },
      "daily": [
        {
          "date": "2026-10-26",
          "total": 1,
          "totalDurationSec": 65,
          "answered": 1,
          "answeredDurationSec": 65,
          "noAnswer": 0,
          "noAnswerDurationSec": 0,
          "byDisposition": { "ANSWERED": 1 }
        },
        {
          "date": "2026-10-27",
          "total": 0,
          "totalDurationSec": 0,
          "answered": 0,
          "answeredDurationSec": 0,
          "noAnswer": 0,
          "noAnswerDurationSec": 0,
          "byDisposition": {}
        }
      ]
    }
  ],
  "summary": {
    "total":    { "count": 8, "maxPerDay": 4, "durationSec": 330, "durationFormatted": "05:30" },
    "answered": { "count": 4, "maxPerDay": 2, "durationSec": 235, "durationFormatted": "03:55" },
    "noAnswer": { "count": 3, "maxPerDay": 2, "durationSec": 75,  "durationFormatted": "01:15" },
    "byDisposition": { "ANSWERED": 4, "BUSY": 1, "NO ANSWER": 3 }
  },
  "formattedText": "Статистика с 26.10.2026 по 27.10.2026\n..."
}
```

### Пример 2.3 — чистый текст (`format=text`)

```bash
curl -H "Authorization: Bearer $JWT" \
  "http://localhost:8081/spa/api/external-api/freepbx/report?dateFrom=2026-10-26&dateTo=2026-10-30&numbers=100,851&format=text"
```

Ответ (`200 OK`, `Content-Type: text/plain; charset=utf-8`):

```text
Статистика с 26.10.2026 по 30.10.2026

Отдел обращений (100)
Всего звонков: 38 / Максимально звонков: 17 / Суммарная продолжительность: 63:23
Отвечено: 18 / Максимально звонков: 8 / Суммарная продолжительность: 43:26
Без ответа: 18 / Максимально звонков: 7 / Суммарная продолжительность: 15:05

Ясиноватая (851)
Всего звонков: 12 / Максимально звонков: 4 / Суммарная продолжительность: 52:46
Отвечено: 12 / Максимально звонков: 4 / Суммарная продолжительность: 52:46
Без ответа: 0
```

> Примечание: продолжительность считается как точная сумма поля `duration` в формате `MM:SS` в общих минутах (напр. `1194:14`, без перевода в часы и без сдвига `+1` сек, который добавляет шапка графика веб-интерфейса FreePBX). В `total` входят все статусы, включая `BUSY` / `FAILED`, поэтому `answered.count + noAnswer.count` может быть меньше `total.count` — полная разбивка видна в `byDisposition`.

---

## 3. GET `/records`

Распечатка звонков строго за **один выбранный день** по одному номеру `dst`. Отдаётся одним ответом без серверной пагинации (с защитным лимитом `5000` строк и флагом `truncated`). Сортировка — новые сверху (`calldate DESC`).

### Все query-параметры

| Параметр | Обязательный | По умолчанию | Допустимые значения / формат | Назначение |
|---|---|---|---|---|
| `date` | **да** | — | `YYYY-MM-DD` (напр. `2026-10-30`) | Один конкретный день (передать диапазон нельзя) |
| `number` | **да** | — | точный внутренний номер `dst` (напр. `151`, `099`) | Номер подразделения. Строгое равенство `dst == number` (`vms251` не попадает в `251`) |
| `disposition` | нет | все статусы | один или несколько через запятую: `ANSWERED`, `NO_ANSWER`, `NO ANSWER`, `BUSY`, `FAILED`, `CONGESTION` и т.д. | Фильтр по статусам звонка (`NO_ANSWER` автоматически преобразуется в `"NO ANSWER"`) |
| `src` | нет | без фильтра | любая подстрока номера (напр. `949305`) | Поиск по части номера звонящего без учёта регистра |
| `groupBy` | нет | пусто (список звонков) | `caller` | Если `caller`, вместо списка звонков `items[]` возвращается сводка по уникальным входящим номерам `callers[]` |
| `format` | нет | `json` | `json`, `csv` | `json` — структура с `summary` и `items`/`callers`; `csv` — файл `calls-{number}-{date}.csv` с UTF-8 BOM и разделителем `;` для Excel |
| `refresh` | нет | `false` | `true`, `1`, `yes` / `false`, `0` | Если `true`, обходит кэш и перевыгружает день с FreePBX |

### Пример 3.1 — распечатка всех звонков за день

```bash
curl -H "Authorization: Bearer $JWT" \
  "http://localhost:8081/spa/api/external-api/freepbx/records?date=2026-10-30&number=151"
```

```json
{
  "date": "2026-10-30",
  "number": "151",
  "departmentName": "Донецкий филиал",
  "cached": true,
  "total": 3,
  "truncated": false,
  "summary": {
    "total": 3,
    "answered": 1,
    "noAnswer": 1,
    "byDisposition": {
      "ANSWERED": 1,
      "BUSY": 1,
      "NO ANSWER": 1
    },
    "uniqueCallers": 2,
    "totalDurationSec": 279,
    "totalDurationFormatted": "04:39",
    "totalBillsec": 256,
    "totalBillsecFormatted": "04:16"
  },
  "items": [
    {
      "uniqueid": "1793366000.43250",
      "linkedid": "1793366000.43250",
      "calldate": "2026-10-30 16:10:00",
      "src": "+79490001122",
      "dst": "151",
      "disposition": "BUSY",
      "durationSec": 12,
      "durationFormatted": "00:12",
      "billsec": 0,
      "billsecFormatted": "00:00",
      "hasRecording": false
    },
    {
      "uniqueid": "1793365191.43238",
      "linkedid": "1793365191.43238",
      "calldate": "2026-10-30 15:59:51",
      "src": "+79493058842",
      "dst": "151",
      "disposition": "NO ANSWER",
      "durationSec": 7,
      "durationFormatted": "00:07",
      "billsec": 0,
      "billsecFormatted": "00:00",
      "hasRecording": false
    },
    {
      "uniqueid": "1793364034.43219",
      "linkedid": "1793364034.43219",
      "calldate": "2026-10-30 15:40:34",
      "src": "+79493058842",
      "dst": "151",
      "disposition": "ANSWERED",
      "durationSec": 260,
      "durationFormatted": "04:20",
      "billsec": 256,
      "billsecFormatted": "04:16",
      "hasRecording": true,
      "audioUrl": "/spa/api/external-api/freepbx/records/1793364034.43219/audio?ext=151"
    }
  ]
}
```

### Пример 3.2 — фильтр по статусам и номеру звонящего

```bash
curl -H "Authorization: Bearer $JWT" \
  "http://localhost:8081/spa/api/external-api/freepbx/records?date=2026-10-30&number=151&disposition=NO_ANSWER,BUSY&src=949305"
```

Вернёт ту же структуру, но отфильтрованную по `disposition IN ('NO ANSWER', 'BUSY')` и `src LIKE '%949305%'` (и `summary` будет пересчитан ровно по отфильтрованным записям).

### Пример 3.3 — группировка по уникальным звонящим (`groupBy=caller`)

Полезно, когда за день на филиал сотни звонков и один абонент звонил несколько раз подряд — вместо длинного списка звонков отдаётся сводка по каждому уникальному номеру `src` (отсортировано по убыванию числа попыток):

```bash
curl -H "Authorization: Bearer $JWT" \
  "http://localhost:8081/spa/api/external-api/freepbx/records?date=2026-10-30&number=151&groupBy=caller"
```

```json
{
  "date": "2026-10-30",
  "number": "151",
  "departmentName": "Донецкий филиал",
  "groupBy": "caller",
  "cached": true,
  "total": 3,
  "truncated": false,
  "summary": {
    "total": 3,
    "answered": 1,
    "noAnswer": 1,
    "byDisposition": { "ANSWERED": 1, "BUSY": 1, "NO ANSWER": 1 },
    "uniqueCallers": 2,
    "totalDurationSec": 279,
    "totalDurationFormatted": "04:39",
    "totalBillsec": 256,
    "totalBillsecFormatted": "04:16"
  },
  "callers": [
    {
      "src": "+79493058842",
      "total": 2,
      "answered": 1,
      "noAnswer": 1,
      "byDisposition": { "ANSWERED": 1, "NO ANSWER": 1 },
      "totalDurationSec": 267,
      "durationFormatted": "04:27",
      "totalBillsec": 256,
      "billsecFormatted": "04:16",
      "firstCall": "2026-10-30 15:40:34",
      "lastCall": "2026-10-30 15:59:51",
      "hasRecording": true
    },
    {
      "src": "+79490001122",
      "total": 1,
      "answered": 0,
      "noAnswer": 0,
      "byDisposition": { "BUSY": 1 },
      "totalDurationSec": 12,
      "durationFormatted": "00:12",
      "totalBillsec": 0,
      "billsecFormatted": "00:00",
      "firstCall": "2026-10-30 16:10:00",
      "lastCall": "2026-10-30 16:10:00",
      "hasRecording": false
    }
  ]
}
```

### Пример 3.4 — выгрузка в CSV для Excel (`format=csv`)

```bash
curl -H "Authorization: Bearer $JWT" \
  -o calls-151-2026-10-30.csv \
  "http://localhost:8081/spa/api/external-api/freepbx/records?date=2026-10-30&number=151&format=csv"
```

Ответ (`200 OK`):

```http
Content-Type: text/csv; charset=utf-8
Content-Disposition: attachment; filename="calls-151-2026-10-30.csv"
```

```csv
Дата и время;Кто звонил;Куда звонили;Статус;Длительность;Разговор;Есть запись;UniqueID
2026-10-30 16:10:00;+79490001122;151;BUSY;00:12;00:00;Нет;1793366000.43250
2026-10-30 15:59:51;+79493058842;151;NO ANSWER;00:07;00:00;Нет;1793365191.43238
2026-10-30 15:40:34;+79493058842;151;ANSWERED;04:20;04:16;Да;1793364034.43219
```

*(Комбинируется с `groupBy=caller`, `disposition` и `src` — в CSV попадут ровно те строки, которые прошли фильтры.)*

---

## 4. GET `/records/{uniqueid}/audio`

Прослушивание или скачивание WAV-записи разговора из FreePBX UCP. Сессия UCP (`crm-recordings`) хранится в памяти процесса и автоматически переавторизуется при истечении.

### Все параметры

| Параметр | Где | Обязательный | По умолчанию | Допустимые значения | Назначение |
|---|---|---|---|---|---|
| `uniqueid` | path | **да** | — | формат Asterisk (`1793364034.43219`) | Идентификатор звонка из поля `items[].uniqueid` |
| `ext` | query | **да** | — | внутренний номер (`151`, `099` и т.д.) | Подразделение из поля `items[].dst` (у `crm-recordings` доступ открыт на 9 номеров подразделений) |
| `download` | query | нет | `0` (`inline`) | `1`, `true` | При `1`/`true` ставит `Content-Disposition: attachment` (скачать файлом); без него — `inline` (воспроизведение) |

### Пример 4.1 — прослушивание (`inline`)

```bash
curl -H "Authorization: Bearer $JWT" \
  "http://localhost:8081/spa/api/external-api/freepbx/records/1793364034.43219/audio?ext=151" \
  -o /dev/null -D -
```

```http
HTTP/1.1 200 OK
Content-Type: audio/wav
Content-Disposition: inline; filename="external-151-+79493058842-20261030-154034-1793364034.43219.wav"
Content-Length: 4102124
Cache-Control: private, max-age=300
```

### Пример 4.2 — скачивание файлом (`download=1`)

```bash
curl -H "Authorization: Bearer $JWT" \
  -o call.wav \
  "http://localhost:8081/spa/api/external-api/freepbx/records/1793364034.43219/audio?ext=151&download=1"
```

```http
HTTP/1.1 200 OK
Content-Type: audio/wav
Content-Disposition: attachment; filename="external-151-+79493058842-20261030-154034-1793364034.43219.wav"
Content-Length: 4102124
Cache-Control: private, max-age=300
```

---

## Рекомендации по интеграции на фронте

1. **Инициализация страницы**: один раз вызвать `GET /departments`, отобразить чекбоксы для сводного отчёта (по умолчанию все отмечены) и выпадающий список филиалов для распечатки за день.
2. **Холодная загрузка отчёта**: первый запрос за 5 дней без кэша занимает ~8–15 сек (за 31 день — до 60 сек). Показывать спиннер, блокировать кнопку отправки и **не делать автоматический retry** по короткому таймауту.
3. **Копирование отчёта**: для кнопки «Скопировать текст» брать готовое `formattedText` прямо из JSON-ответа `/report`, без повторного запроса с `format=text`.
4. **Переход из отчёта в распечатку**: если запрашивать `/report` с `includeDaily=true`, можно сделать даты внутри филиала кликабельными — клик по дню открывает `/records?date=...&number=...` мгновенно из уже прогретого подневного кэша.
5. **Фильтрация в распечатке**: `/records` отдаёт весь день целиком (обычно до ~1000 записей), поэтому фильтрацию по статусу, поиск по номеру звонящего и сортировку таблицы удобно делать мгновенно в памяти браузера, а `?format=csv` использовать для кнопки «Экспорт в Excel».
6. **Плеер аудиозаписей**: тег `<audio src="...">` не умеет отправлять `Authorization: Bearer`, поэтому загружать запись через `fetch` в `Blob` (как в `voicemail`) и освобождать URL при смене записи / закрытии компонента:

```js
const res = await fetch(record.audioUrl, {
  headers: { Authorization: `Bearer ${token}` },
});
if (!res.ok) {
  const err = await res.json().catch(() => ({}));
  throw new Error(err.error || 'Не удалось загрузить запись');
}
const blobUrl = URL.createObjectURL(await res.blob());
audio.src = blobUrl;
// После смены записи или размонтирования:
// URL.revokeObjectURL(blobUrl);
```

---

## Коды ответов и примеры ошибок

| Код | Когда | Пример ответа |
|---|---|---|
| `200` | успех | JSON / `text/plain` / `text/csv` / `audio/wav` |
| `400` | неверные даты, `dateFrom > dateTo`, период > 31 дня, некорректные `numbers`/`uniqueid`/`ext`/`format` | `{"error": "Максимальный период отчёта — 31 дн."}` |
| `401` | нет JWT или токен невалиден | `{"error": "unauthorized", "code": "unauthorized"}` |
| `403` | нет роли `ROLE_CITIZEN_APPEAL` либо у UCP нет доступа к записям указанного `ext` | `{"error": "Нет доступа к записям номера 153"}` |
| `404` | аудиозапись с таким `uniqueid` не найдена на АТС | `{"error": "Аудиозапись не найдена"}` |
| `502` | FreePBX недоступен или вернул ошибку | `{"error": "Не удалось получить статистику звонков из FreePBX"}` |
| `503` | переменные `FREEPBX_*` не заданы в `.env` | `{"error": "Интеграция с FreePBX не настроена"}` |
| `504` | превышен таймаут ожидания ответа от FreePBX | `{"error": "Не удалось получить статистику звонков из FreePBX (превышено время ожидания)"}` |
