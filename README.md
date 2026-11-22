# meters

Сбор показаний приборов учёта (вода, газ, электроэнергия, тепло): шлюз-симулятор → сервер → PostgreSQL. Выпускной проект курса Go.

Сервер принимает от шлюзов пакеты показаний и heartbeat, проверяет и хранит показания, находит аномалии, считает абоненту расход и начисление за месяц. Шлюз-симулятор моделирует приборы, буферизует показания на диске и отправляет их через worker pool с повторами.

## Разработка

Нужен [mise](https://mise.jdx.dev): он ставит Go и golangci-lint нужных версий.

```sh
mise install          # Go 1.26, golangci-lint v2
mise run build        # bin/server, bin/gateway
mise run check        # lint + go test -race + build
mise tasks            # все задачи
```

Интеграционные тесты поднимают PostgreSQL через testcontainers, поэтому нужен запущенный Docker:

```sh
mise run test-integration   # go test -race -tags=integration ./...
```

Если Docker работает не через `/var/run/docker.sock` (Rancher Desktop, Colima), укажите сокет в `mise.local.toml` (он не попадает в git):

```toml
[env]
DOCKER_HOST = "unix:///Users/<you>/.rd/docker.sock"
TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE = "/var/run/docker.sock"
```

## Запуск в Docker

```sh
cp .env.example .env    # затем замените все change-me, например: openssl rand -hex 32
mise run up             # docker compose up -d --build: PostgreSQL + сервер
curl -i localhost:8080/ping
mise run down
```

Сервер слушает `127.0.0.1:8080`, миграции применяются при старте. Если заданы `ADMIN_LOGIN` и `ADMIN_PASSWORD`, при старте создаётся первый администратор; повторный старт его не меняет.

Проверка стенда — `mise run smoke` (`scripts/smoke.sh`):
- вход админом, регистрация абонента, `401`/`403` по ролям, добавление подтипа;
- создание шлюза, пакет показаний с подписью, повтор `batch_id`;
- `401` без ключа шлюза, `400` с неверной подписью, `403` заблокированному шлюзу;
- heartbeat с подписью применяется, его повтор — нет, `seq: 0` — `400`; `/status` показывает снимок, шлюз в списке `online`, страница `/` содержит его имя.

Нужны `curl`, `jq`, `openssl` и `python3`. Каждый прогон оставляет в базе абонента `smoke-<время>`, подтип газа `smoke_<время>`, шлюз `smoke-<время>` и прибор `SMOKE-<время>` в статусе `pending`. Другой адрес сервера: `BASE_URL=http://host:port mise run smoke`.

### Шлюзы-симуляторы

Шлюзам нужны API-ключи, которые выдаёт сервер, поэтому они запускаются вторым шагом:

```sh
mise run up                              # сервер и PostgreSQL
mise run gateway-keys                    # создаёт два шлюза, печатает GATEWAY_1_KEY=… и GATEWAY_2_KEY=…
# скопируйте обе строки в .env (скрипт сам файл не меняет)
COMPOSE_PROFILES=gateways mise run up    # + gateway-1 и gateway-2
mise run logs gateway-1                  # "batch sent" каждые 10 с
```

Ключ показывается один раз: повторный запуск `gateway-keys` создаёт ещё два шлюза, старые можно заблокировать через API.

Каждый шлюз моделирует `DEVICES` приборов (в compose — 50). Модельное время стартует на `BACKFILL` (30 суток) в прошлом и идёт в `SPEED` (3600) раз быстрее реального: за ~12 минут шлюз «проживает» месяц показаний и дальше работает в реальном времени. Каждый прибор даёт показание на каждый целый час. Предпоследний прибор через 3 модельных суток «отматывается» на 5 %, последний — замолкает.

Пока администратор не одобрит приборы (этап L5), сервер держит их в статусе `pending` и отвечает на их показания `device_not_active` — шлюз удаляет такие показания из буфера. Посмотреть приборы:

```sh
docker compose exec postgres psql -U meters -c 'SELECT gateway_id, status, count(*) FROM devices GROUP BY 1, 2'
```

Кроме пакетов, каждые `-r` секунд шлюз отправляет heartbeat — полный снимок своего состояния: счётчики с момента старта, размер буфера, память, загрузку CPU, свободное место на диске (`gopsutil`), heap и число горутин (`runtime`). Метрики собираются отдельно, каждые `-p` секунд. При каждом старте у шлюза новый `boot_id`, а счётчики начинаются с нуля. Неотправленный heartbeat не копится: следующий снимок всё равно несёт те же итоги.

Буфер шлюза хранится в томе (`/data/gateway-buffer.json`) вместе с модельным временем и показаниями счётчиков: после `docker compose restart gateway-1` шлюз продолжает с того же места, приборы не начинают счёт заново.

### Страница состояния

`http://localhost:8080/` — HTML-страница без авторизации (персональных данных на ней нет): шлюзы со статусом связи, временем последнего heartbeat, uptime, буфером, счётчиками и метриками хоста; приборы по статусам; число показаний за последний час.

Статус связи шлюза:
- `blocked` — заблокирован администратором;
- `no_data` — ни одного heartbeat;
- `online` — последний heartbeat не старше трёх его интервалов (`report_interval_s`);
- `offline` — дольше.

Проверка на стенде: оба шлюза `online`; после `docker compose stop gateway-2` через 30 с (3 × 10 с) он становится `offline`, после `docker compose start gateway-2` — снова `online`.

## Локальный запуск без Docker

Нужен PostgreSQL 16. Настройки берутся из переменных окружения или флагов (`bin/server -h`), переменная окружения важнее флага:

```sh
mise run build
export DATABASE_DSN='postgres://meters@localhost:5432/meters?sslmode=disable'
export PGPASSWORD=...   # пароль отдельно от DSN
export JWT_SECRET=...   # не короче 32 байт
bin/server
```

## API

Ошибки возвращаются как `{"error": "..."}`. Защищённые методы требуют заголовок `Authorization: Bearer <token>`: без него или с плохим токеном — `401`, не та роль — `403`.

```sh
# Регистрация абонента: сразу возвращает токен; логин занят — 409
curl -s localhost:8080/api/user/register -H 'Content-Type: application/json' \
  -d '{"login": "ivan", "password": "<8–72 байта>"}'
# → {"token":"eyJ..."}

# Вход: неверная пара — 401
TOKEN=$(curl -s localhost:8080/api/user/login -H 'Content-Type: application/json' \
  -d '{"login": "ivan", "password": "<...>"}' | jq -r .token)

# Справочник типов и подтипов (любая роль)
curl -s localhost:8080/api/meter-types -H "Authorization: Bearer $TOKEN"
# → [{"code":"electricity","name":"Электроэнергия","subtypes":[{"code":"active_energy","name":"Активная энергия","unit":"kWh"}, ...]}, ...]

# Добавить тип (только admin; без type_code)
curl -s localhost:8080/api/admin/meter-types -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' -d '{"code": "steam", "name": "Пар"}'
# → 201 {"code":"steam","name":"Пар","subtypes":[]}

# Добавить подтип: с type_code, unit обязателен; код занят — 409, нет такого типа — 422
curl -s localhost:8080/api/admin/meter-types -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"type_code": "steam", "code": "process_steam", "name": "Технологический пар", "unit": "t"}'
# → 201 {"type_code":"steam","code":"process_steam","name":"Технологический пар","unit":"t"}
```

Коды типов и подтипов: 2–32 символа, первый — `a-z`, дальше `a-z`, `0-9`, `_`. Коды подтипов уникальны во всём справочнике.

### Шлюзы (админ)

```sh
# Создать шлюз: ключ показывается только в этом ответе (Cache-Control: no-store)
curl -s localhost:8080/api/admin/gateways -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' -d '{"name": "Шлюз 17"}'
# → 201 {"id":1,"name":"Шлюз 17","blocked":false,"last_heartbeat_at":null,"connection":"no_data","created_at":"...","key":"gwk_..."}

# Список шлюзов (без ключей); connection: blocked, no_data, online, offline
curl -s localhost:8080/api/admin/gateways -H "Authorization: Bearer $ADMIN_TOKEN"

# Последний применённый heartbeat; ни одного или нет шлюза — 404
curl -s localhost:8080/api/admin/gateways/1/status -H "Authorization: Bearer $ADMIN_TOKEN"
# → {"received_at":"...","heartbeat":{"boot_id":"...","seq":42,"sent_at":"...","report_interval_s":10,...}}

# Заблокировать / разблокировать: 200 со шлюзом, повтор — не ошибка, нет шлюза — 404
curl -s -X POST localhost:8080/api/admin/gateways/1/block -H "Authorization: Bearer $ADMIN_TOKEN"
curl -s -X POST localhost:8080/api/admin/gateways/1/unblock -H "Authorization: Bearer $ADMIN_TOKEN"
```

### API шлюзов (`/gateway/v1`)

Шлюз передаёт свой ключ в `X-Gateway-Key`. Если сервер запущен с ключом подписи (`KEY`, флаг `-k`), тело запроса подписывается: `HashSHA256: hex(HMAC-SHA256(тело, KEY))`. Подпись считается от несжатого тела. Ответ подписан тем же способом.

Порядок проверок:
1. Ключ шлюза: нет или неверный — `401`, шлюз заблокирован — `403`.
2. Подпись: нет или неверная — `400`.
3. Тело пакета.

Ответы с ошибками тоже подписаны.

```sh
# Пакет показаний; GATEWAY_KEY и KEY — в окружении
cat >batch.json <<'JSON'
{"batch_id": "gw-17-000001",
 "items": [{"device_serial": "WM-2024-0001234", "model": "WaterMeter-X1",
            "device_status": {"battery_pct": 92, "rssi": -112, "error_codes": []},
            "readings": [{"measured_at": "2026-11-21T10:00:00Z", "value": "123.456"}]}]}
JSON
SIG=$(openssl dgst -sha256 -hmac "$KEY" -r batch.json | cut -d' ' -f1)
curl -s localhost:8080/gateway/v1/readings -H 'Content-Type: application/json' \
  -H "X-Gateway-Key: $GATEWAY_KEY" -H "HashSHA256: $SIG" --data-binary @batch.json
# → {"accepted":0,"duplicates":0,"rejected":[{"device_serial":"WM-2024-0001234","index":0,"reason":"device_not_active"}]}
```

Heartbeat подписывается так же:

```sh
cat >hb.json <<'JSON'
{"boot_id": "6f1c2a9e-3b7d-4e8a-9c41-2d5f7e8a1b03", "seq": 42, "sent_at": "2026-11-22T10:00:00Z",
 "report_interval_s": 10, "uptime_s": 420, "buffered_readings": 0, "devices_heard": 50,
 "totals": {"readings_collected": 1200, "batches_sent": 42, "send_errors": 0, "send_retries": 1},
 "host": {"mem_total_bytes": 8589934592, "mem_free_bytes": 4294967296, "cpu_pct": [12.5, 3.0], "disk_free_bytes": 53687091200},
 "runtime": {"heap_alloc_bytes": 4194304, "goroutines": 12}}
JSON
SIG=$(openssl dgst -sha256 -hmac "$KEY" -r hb.json | cut -d' ' -f1)
curl -s localhost:8080/gateway/v1/heartbeat -H 'Content-Type: application/json' \
  -H "X-Gateway-Key: $GATEWAY_KEY" -H "HashSHA256: $SIG" --data-binary @hb.json
# → {"applied":true}
```

Сервер применяет снимок одним запросом, если у него тот же `boot_id` и больший `seq`, или другой `boot_id` и более поздний `sent_at` (шлюз перезапустился). Иначе — `{"applied":false}`: повтор или опоздавший снимок, для шлюза это тоже успех. `last_heartbeat_at` обновляется в обоих случаях. `400` — неверный снимок: `boot_id` не UUID, `seq` 0, `report_interval_s` вне 1…3600, `sent_at` позже текущего времени больше чем на 5 минут, `cpu_pct` пустой или больше 256 значений, значение вне 0…100, `mem_free_bytes` больше `mem_total_bytes`.

`openssl dgst -hmac` получает ключ в аргументах командной строки, и его видно в `ps`. Для примера это допустимо; `scripts/smoke.sh` считает подпись через `python3` и берёт ключ из окружения.

- **Незнакомый серийный номер** становится прибором в статусе `pending`. Его показания отклоняются с причиной `device_not_active`, пока администратор не одобрит прибор (L5).
- **Повтор `batch_id`** от того же шлюза возвращает сохранённый ответ и ничего не записывает.
- **Причины отказа** в `rejected`: `future_ts`, `too_old`, `invalid_value`, `device_not_active`, `device_blocked`, `invalid_status` (`index: -1`). `index` — позиция показания в массиве `readings` элемента.
- **`400` на весь пакет:**
  - неверный JSON или тип поля;
  - больше 5000 показаний;
  - пустой `items`;
  - неверный `batch_id`, `device_serial` или `model`.
- **Неизвестные поля** в JSON шлюза игнорируются.

## Структура

| Путь | Что внутри |
|---|---|
| `cmd/server`, `cmd/gateway` | точки входа: `run(ctx)`, graceful shutdown по SIGINT/SIGTERM |
| `internal/config` | флаги и переменные окружения, валидация, маскирование секретов |
| `internal/logger` | zap и middleware логирования запросов |
| `internal/httpapi` | роутер chi, хендлеры `/api`, `/gateway/v1`, `/ping`, страница `/`; `middleware` — gzip, лимит тела, JWT и роли, ключ шлюза, подпись `HashSHA256` |
| `internal/app` | жизненный цикл HTTP-сервера, коды выхода |
| `internal/domain` | сущности и правила: логин, пароль, коды справочника, значение показания, проверка пакета, опорное показание и `decrease`, heartbeat и его проверка, статус связи шлюза; ошибки домена |
| `internal/service` | сценарии: регистрация, вход, первый админ, справочник типов, шлюзы и их ключи, приём пакетов |
| `internal/auth` | пароли bcrypt, токены HS256 |
| `internal/sign` | HMAC-SHA256 для подписи запросов и ответов шлюзов |
| `internal/gateway` | симулятор шлюза: модельные часы, приборы и профили, буфер с показаниями «в отправке», файл буфера, HTTP-клиент с лимитом `-l`, worker pool отправки, heartbeat, счётчики (`atomic`), метрики `gopsutil` и `runtime` |
| `internal/retry` | повторы при обрыве связи с БД и с сервером (паузы 1/3/5 с) |
| `internal/storage` | интерфейсы репозиториев; `memory` — для тестов, `postgres` — пул pgx, миграции goose, репозитории; `storagetest` — общие контрактные тесты |
| `scripts/smoke.sh` | проверка запущенного стенда |
| `scripts/gateway-keys.sh` | регистрация двух шлюзов стенда, печать их ключей |
| `migrations` | SQL-миграции, встроены в бинарник |
