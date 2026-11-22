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
mise run test-it 'TestBilling_Contract' ./internal/storage/postgres/   # выборочно, без кэша
mise run test-coverage      # unit + интеграционные с -race, отчёт coverage.html; ниже 60 % — ошибка
```

Покрытие считается по unit- и интеграционным тестам вместе, как в CI: слой PostgreSQL проверяется на настоящей БД, а не моками. `scripts/coverage.sh` печатает итог и пять самых слабых пакетов; вспомогательные пакеты тестов (`storagetest`, `pgtest`) в итог не входят — это тестовый код без собственных тестов (`EXCLUDE=` — считать всё). На 2026-11-23: 93,3 % (без исключений — 71,2 %).

### Тесты по требованиям ТЗ (п. 10.4)

| Требование | Где проверяется |
|---|---|
| Проверка показаний и состояния прибора, `nil` и `[]` в `error_codes` | `domain`: `TestValidateBatch_ReadingChecks`, `TestValidateBatch_DeviceState`, `TestValidateBatch_NilVsEmptyErrorCodes`, `TestMergeState` |
| Опорное показание, откат 100 → 90 → 91 | `domain`: `TestClassify`; `storagetest`: «decrease uses stored readings: roll-back 100 -> 90 -> 91 across batches», «decrease: one anomaly for a roll-back 100 -> 90 -> 91» |
| Досылка старых показаний | `domain`: `TestClassify` («late reading …»); `storagetest`: «a late older state neither overwrites nor decides», «no_data closes on a fresh reading, not on a late old one» |
| Правила аномалий, пороги 15/20 % | `domain`: `TestStateRules`, `TestStateChanges`, `TestNoDataChange`; `storagetest`: «low_battery: opens below 15, holds at 17, closes at 21, opens anew»; `worker`: `TestRunOnce_Cutoffs` |
| Расход: сумма по дням = месяц, пропуск месяца, нет показаний | `domain`: `TestConsumption_DaysAddUpToTheMonth` (200 случайных историй с пропусками и откатами), `TestCountAt`; `service`: `TestDevices_Consumption`; на PostgreSQL — `TestDevices_Postgres` |
| Начисление, half-up, нет тарифа | `domain`: `TestBuildBill`, `TestBuildBill_Total`; `service`: `TestBills`; на PostgreSQL — `TestBills_Postgres` |
| Подпись `HashSHA256` | `sign`: `TestSum`, `TestVerify`; `middleware`: `TestVerifyRequest`, `TestSignResponse`, `TestSign_WithGzip`; `httpapi`: `TestGatewayGroup_Order` |
| Приоритет конфигурации | `config`: `TestLoadServer_Priority`, `TestLoadGateway_FlagsAndEnv` |
| `Heartbeat`: проверка и правила применения (повтор, меньший `seq`, смена `boot_id`, запоздавший снимок прошлого запуска) | `domain`: `TestHeartbeat_Validate`; `storagetest.HeartbeatRules`: «the table of spec 6.1», «parallel snapshots of one gateway: the highest seq stays» |
| Хендлеры через `httptest` с подменой хранилища | весь `internal/httpapi/*_test.go`: роутер над memory-хранилищем, сбои — через сломанные сервисы (`Test…_InternalError`) |
| Симулятор: буфер — сохранение, загрузка, атомарная запись | `gateway`: `TestSaveLoad_RoundTrip`, `TestSave_FailureKeepsOldFile`, `TestLoad_MissingDamagedUnknown` |
| Симулятор: показания «в отправке» не попадают в параллельный пакет | `gateway`: `TestBuffer_InFlightIsNotTakenTwice`, `TestSender_PoolLimitAndExactlyOnce` |
| Симулятор: реакция на `400`/`401`/`403`, повторы | `gateway`: `TestClient_NoRetryOn4xx`, `TestClient_RetriesServerErrors`, `TestSender_Outcomes`, `TestRun_WrongKeyKeepsReadings` |
| Симулятор: ограничение worker pool | `gateway`: `TestSender_PoolLimitAndExactlyOnce`, `TestClient_ConcurrencyLimit` |
| Симулятор: модельное время догоняет реальное и не обгоняет его | `gateway`: `TestClock_RunsFastThenCatchesUp`, `TestClock_NeverAhead` |
| Гонки: два параллельных пакета с одним прибором, параллельный повтор `batch_id` | `storagetest`: «parallel batches for one new device create it once», «parallel repeats of one batch: one is processed, all answer the same», «parallel batches with decreases of one device: one anomaly»; PostgreSQL: `TestIngest_ParallelBatchesOneDevice`, `TestIngest_NoDeadlocks` |
| `synctest`: повторы 1/3/5 с (шлюз и БД) | `retry`: `TestDo`, `TestDo_CancelDuringPause`; `gateway`: `TestClient_RecoversAfterTransientFailures`; `postgres`: `TestNewRetrier_LogsEachRetry` |
| `synctest`: интервалы `-p`/`-r`, сохранение `-i` | `gateway`: `TestCollector_Run`, `TestHeartbeater_Run`, `TestSaver_Interval` |
| `synctest`: «нет связи» после 3 пропущенных интервалов | `httpapi`: `TestGatewayList_Connection`; `domain`: `TestGatewayConnection` |
| `synctest`: ускоренное время симулятора | `gateway`: `TestClock_*` |
| `synctest`: graceful shutdown | `app`: `TestServeHTTP_ShutdownWaitsForInFlightRequest`, `TestServeHTTP_ShutdownTimeout`; `gateway`: `TestSender_Shutdown`, `TestHeartbeater_ShutdownIsNotAnError` |
| Интеграционный тест приёма пакета с реальной БД | `postgres`: `TestReadings_Contract` (все контрактные тесты приёма на PostgreSQL), `TestIngest_ConnectionKilledMidTransaction`; сквозные — `TestDevices_Postgres`, `TestRun_Postgres` (весь сервер, два старта) |
| Все тесты с `-race`, покрытие ≥ 60 % | `mise run check`, `mise run test-coverage`, CI (`scripts/coverage.sh`) |

`time.Sleep` в тестах — внутри `synctest.Test` (виртуальное время). Исключения — интеграционные тесты, ждущие настоящую сеть или БД (`TestRun_Postgres`, `TestIngest_ConnectionKilledMidTransaction`): там `synctest` неприменим (п. 10.4).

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

PostgreSQL доступен только с этой машины, на `127.0.0.1:5432` (база и пользователь `meters`, пароль — `POSTGRES_PASSWORD` из `.env`):

```sh
docker compose exec postgres psql -U meters -d meters        # без пароля, через контейнер
set -a; . ./.env; set +a
PGPASSWORD="$POSTGRES_PASSWORD" psql -h localhost -U meters -d meters   # локальный psql или IDE
```

Если порт 5432 занят своим PostgreSQL, поменяйте левую часть в `docker-compose.yml` (например, `127.0.0.1:5433:5432`) и подключайтесь с `-p 5433`.

Проверка стенда — `mise run smoke` (`scripts/smoke.sh`):
- вход админом, регистрация абонента, `401`/`403` по ролям, добавление подтипа;
- создание шлюза, пакет показаний с подписью, повтор `batch_id`;
- `401` без ключа шлюза, `400` с неверной подписью, `403` заблокированному шлюзу;
- heartbeat с подписью применяется, его повтор — нет, `seq: 0` — `400`; `/status` показывает снимок, шлюз в списке `online`, страница `/` содержит его имя;
- одобрение прибора (`403` абоненту, `422` неизвестному владельцу, `409` повтору), принятое показание, список приборов абонента без `owner_login`, показания и расход, `404` другому абоненту, `device_blocked` после блокировки;
- состояние прибора в списке, `low_battery` и `device_error` открываются и закрываются самим прибором, `decrease` — откатом, другой абонент их не видит, закрывает `decrease` только админ (`403` абоненту, повтор — `200`), блок аномалий на странице `/`;
- второй прибор `SMOKE-<время>-2` подтипа `smoke_<время>`: до тарифа строка начисления с `null` и `needs_review`; тариф (`403` абоненту, `409` на ту же дату, `422` неизвестному подтипу, `400` на 5 знаков цены), затем точная сумма `2.500 × 10.002 = 25.01` (half-up), закрытый `decrease` за месяц всё равно даёт `needs_review`, итог = сумма строк, другой абонент строк не видит, админ — через `?owner=`.

Нужны `curl`, `jq`, `openssl` и `python3`. Каждый прогон оставляет в базе абонентов `smoke-<время>` и `smoke-<время>-b`, подтип газа `smoke_<время>` с тарифом от 2000-01-01, шлюз `smoke-<время>` и одобренные приборы `SMOKE-<время>` и `SMOKE-<время>-2`. Месяц начисления smoke берёт в `TIMEZONE` (по умолчанию `Asia/Almaty`). Другой адрес сервера: `BASE_URL=http://host:port mise run smoke`.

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

Каждый шлюз моделирует `DEVICES` приборов (в compose — 50). Модельное время стартует на `BACKFILL` (30 суток) в прошлом и идёт в `SPEED` (3600) раз быстрее реального: за ~12 минут шлюз «проживает» месяц показаний и дальше работает в реальном времени. Каждый прибор даёт показание на каждый целый час, а с ним — своё состояние: заряд батареи (−0,01 % в час), уровень сигнала и коды ошибок. Особые приборы, по индексу с конца:

| Прибор | Поведение | Аномалия на сервере |
|---|---|---|
| последний | через 3 модельных суток замолкает | `no_data` (воркер) |
| предпоследний | через 3 модельных суток «отматывается» на 5 % | `decrease` |
| третий с конца | теряет 1 % заряда в час, на 5 % батарею меняют | `low_battery` открывается и закрывается |
| четвёртый с конца | каждые третьи модельные сутки сообщает `E07` | `device_error` открывается и закрывается |

Пока администратор не одобрит приборы, сервер держит их в статусе `pending` и отвечает на их показания `device_not_active` — шлюз удаляет такие показания из буфера.

### Одобрение приборов (демо)

```sh
# сначала добавьте в .env строку DEMO_PASSWORD (не короче 8 байт)
mise run approve-devices    # регистрирует абонента demo и одобряет на него все pending-приборы
```

Подтип выбирается по модели симулятора: `SimWater-1` → `cold_water`, `SimGas-1` → `natural_gas`, `SimPower-1` → `active_energy`, `SimHeat-1` → `heat`. Адрес — «Демо, кв. <id>». Повторный запуск одобряет приборы, появившиеся с прошлого раза.

Начальное показание — `0`. Сервер не знает текущий отсчёт `pending`-прибора: его показания до одобрения не хранятся (ТЗ п. 5). Ноль никогда не даёт ложного `decrease`, но в день одобрения расход прибора равен всему его отсчёту (у симулятора — до 1000 единиц). Графики расхода смотрите со следующих суток.

После одобрения на странице `/` растёт «показаний за последний час», а абонент `demo` видит свои приборы, показания и расход (раздел «Приборы» в API).

### Тарифы и начисление (демо)

```sh
mise run demo-tariffs       # тарифы с 2026-01-01: cold_water 180.00, natural_gas 30.50, active_energy 25.69; у heat тарифа нет
```

Затем абонент `demo` (или админ, с `?owner=demo`) смотрит `GET /api/bills/<ГГГГ-ММ>`. Строки приборов тепла — с `"price": null`, и всё начисление помечено `needs_review` — так нарочно, чтобы было видно правило «нет тарифа». Повторный запуск безопасен: существующий тариф отвечает `409`, скрипт так и пишет. Помните про начальное показание `0` (раздел выше): в месяц одобрения начисление включает весь отсчёт симулятора.

### Аномалии (демо)

Аномалии ищутся только у одобренных (`active`) приборов. Если приборы одобрены уже после того, как шлюз догнал реальное время, откат и замолкание остались в модельном прошлом: их показания были отброшены как `device_not_active`. Чтобы увидеть все четыре кода, дайте шлюзам пройти месяц заново — уже с одобренными приборами:

```sh
docker compose stop gateway-1 gateway-2
docker compose rm -f gateway-1 gateway-2
docker volume rm meters_gateway1 meters_gateway2   # удаляет буферы шлюзов: неотправленные показания пропадут
COMPOSE_PROFILES=gateways mise run up
```

Серийные номера приборов выводятся из ключа шлюза, поэтому после сброса это те же одобренные приборы. За ~12 минут шлюзы досылают 30 модельных суток: сервер принимает историю, находит откат (`decrease`), циклы разряда (`low_battery`) и ошибок (`device_error`), а воркер — раз в 30 с (`ANOMALY_INTERVAL` в compose) — `no_data` у замолчавшего прибора. Смотреть — на странице `/` и в `GET /api/anomalies` (абонент `demo` или админ).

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

### Приборы

Жизненный цикл (ТЗ п. 5): прибор появляется в статусе `pending` с первым пакетом шлюза; администратор одобряет (`active`) или отклоняет (`rejected`) его; активный прибор можно заблокировать (`blocked`) и разблокировать. Показания сохраняются только у `active`.

```sh
# Список: абонент — свои приборы, админ — все (с owner_login); ?status=pending|active|blocked|rejected
curl -s 'localhost:8080/api/devices?status=pending' -H "Authorization: Bearer $ADMIN_TOKEN"
# → [{"id":7,"serial":"WM-2024-0001234","model":"WaterMeter-X1","status":"pending","subtype_code":null,"unit":null,
#     "address":null,"initial_value":null,"gateway_id":1,"created_at":"...","activated_at":null,"state":null,"owner_login":null}]

# Одобрить (только admin): владелец — зарегистрированный абонент
curl -s localhost:8080/api/admin/devices/7/approve -H "Authorization: Bearer $ADMIN_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"subtype_code":"cold_water","owner_login":"ivan","address":"ул. Абая 1, кв. 5","initial_value":"123.456"}'
# → 200 с прибором; 404 — нет прибора, 409 — не pending, 422 — нет подтипа или владелец не абонент

# Отклонить / заблокировать / разблокировать: повтор — не ошибка, недопустимый переход — 409
curl -s -X POST localhost:8080/api/admin/devices/7/block -H "Authorization: Bearer $ADMIN_TOKEN"

# Показания за [from, to), RFC 3339, не больше 366 суток
curl -s 'localhost:8080/api/devices/7/readings?from=2026-11-01T00:00:00Z&to=2026-11-02T00:00:00Z' -H "Authorization: Bearer $TOKEN"
# → [{"measured_at":"2026-11-01T10:00:00Z","value":"123.900","is_decrease":false}, ...]

# Расход за [from, to) по дням или месяцам; даты — в часовом поясе TIMEZONE
curl -s 'localhost:8080/api/devices/7/consumption?from=2026-10-01&to=2026-12-01&granularity=month' -H "Authorization: Bearer $TOKEN"
# → {"unit":"m3","granularity":"month","periods":[{"from":"2026-10-01","to":"2026-11-01","consumption":"7.420"}, ...]}
```

- **Чужой прибор** — `404`, а не `403` (ТЗ п. 4). `owner_login` видит только администратор.
- **Время со смещением** в query нужно кодировать: `+` читается как пробел. Пишите `2026-11-01T05:00:00%2B05:00` или `2026-11-01T00:00:00Z`.
- **Расход** (ТЗ п. 8.2): за период `[A, B)` — отсчёт на `B` минус отсчёт на `A`. Отсчёт на момент `T` — последнее показание без флага `decrease`, измеренное раньше `T`; если его нет или `T` не позже одобрения — начальное показание. Поэтому сумма расхода по дням всегда равна расходу за месяц, пропуск показаний не искажает следующий период, а до одобрения расход — ноль. Границы суток и месяцев — по `TIMEZONE`, крайние месяцы могут быть неполными; не больше 366 дней или 120 месяцев. Отрицательный расход возможен, только если показания пришли не по порядку времени; он не обрезается.
- **`state`** — последнее техническое состояние: `{"battery_pct", "rssi", "error_codes", "reported_at", "updated_at"}` или `null`, если прибор его не присылал. Хранится и у `pending`-прибора — админ видит заряд и сигнал до одобрения (ТЗ п. 5). Поле, которое прибор ни разу не передавал, — `null`; `error_codes` — `[]`, пока кодов не было. Состояние, досланное позже более нового (из буфера шлюза), не записывается: момент состояния — время самого позднего показания в пакете (ТЗ п. 6.1).

### Аномалии

```sh
# Абонент — аномалии своих приборов, админ — все; ?status=open|resolved, ?device_id=
curl -s 'localhost:8080/api/anomalies?status=open' -H "Authorization: Bearer $TOKEN"
# → [{"id":12,"device_id":7,"device_serial":"WM-2024-0001234","code":"low_battery","status":"open",
#     "started_at":"2026-11-22T10:00:00Z","resolved_at":null,"details":{"battery_pct":9}}, ...]

# Закрыть (только admin): повтор — 200 без изменений, нет — 404
curl -s -X POST localhost:8080/api/admin/anomalies/12/resolve -H "Authorization: Bearer $ADMIN_TOKEN"
```

| Код | Когда открывается | Когда закрывается | `details` |
|---|---|---|---|
| `decrease` | при приёме: показание меньше опорного (ТЗ п. 6.1); одна на прибор, пока открыта | администратором | `measured_at`, `value` |
| `low_battery` | при приёме: заряд ниже 15 % | заряд 20 % и выше (между 15 и 19 — ничего: гистерезис) | `battery_pct` |
| `device_error` | при приёме: непустой `error_codes` | прибор прислал `error_codes: []` | `error_codes` |
| `no_data` | воркер: последнее показание (или одобрение, если показаний нет) старше 48 ч | пришло показание моложе 48 ч | `last_reading_at` |

- Правила работают только для `active`-приборов. Пока по прибору открыта аномалия с кодом, новая с тем же кодом не создаётся.
- `started_at` — начало проблемы (время показания, состояния, последнего показания перед молчанием), а не момент обнаружения.
- Администратор может закрыть аномалию любого кода; если условие сохраняется, правило откроет новую.
- Воркер работает в процессе сервера: сразу при старте и раз в `ANOMALY_INTERVAL` секунд (по умолчанию 600, на стенде 30). Он же удаляет записи об обработанных пакетах старше `BATCH_RETENTION_DAYS` (7 дней): после этого тот же `batch_id` обрабатывается заново.

### Тарифы и начисление

```sh
# Тариф (только admin): цена за единицу подтипа с даты valid_from; цена — строка, до 10 цифр до точки и 4 после
curl -s -X POST localhost:8080/api/admin/tariffs -H "Authorization: Bearer $ADMIN_TOKEN" \
  -d '{"subtype_code":"cold_water","price":"180","valid_from":"2026-01-01"}'
# → 201 {"id":1,"subtype_code":"cold_water","unit":"m3","price":"180.00","valid_from":"2026-01-01"}
#   400 — формат, 409 — у подтипа уже есть тариф с этой даты, 422 — нет подтипа

# Список тарифов (только admin), ?subtype=
curl -s 'localhost:8080/api/admin/tariffs?subtype=cold_water' -H "Authorization: Bearer $ADMIN_TOKEN"

# Начисление за месяц: абонент — свои приборы, админ — все (?owner=login — одного абонента)
curl -s localhost:8080/api/bills/2026-10 -H "Authorization: Bearer $TOKEN"
# → {"period":"2026-10","lines":[{"device_id":7,"serial":"WM-2024-0001234","owner_login":"ivan","subtype":"cold_water",
#     "unit":"m3","consumption":"7.420","price":"180.00","amount":"1335.60","needs_review":false,"reasons":[]}],
#    "total":"1335.60","needs_review":false}
```

- **Расход** строки — тот же, что `GET …/consumption?granularity=month` за этот месяц (границы — по `TIMEZONE`). В начисление входят приборы, одобренные до конца месяца, в том числе заблокированные позже; прибор без показаний — строка с нулём.
- **Цена** — тариф подтипа, действующий на **первый день** месяца (последний с `valid_from` не позже). Тарифы не меняются и не удаляются; тариф, заведённый задним числом, меняет и прошлые начисления — счета не хранятся, начисление считается по запросу.
- **Сумма** = расход × цена, округление до копеек half-up (`25.005 → 25.01`), вся арифметика десятичная (`shopspring/decimal`), без `float64`. `total` — сумма уже округлённых строк, поэтому всегда с ними сходится.
- **`needs_review`** у строки — с причинами в `reasons`: `no_tariff` (тогда `price` и `amount` — `null`, в `total` строка не входит), `no_data`, `decrease` — если аномалия с этим кодом пересекалась с месяцем, даже если уже закрыта. У начисления `needs_review` — если хоть одна строка требует проверки.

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
| `internal/domain` | сущности и правила: логин, пароль, коды справочника, значение показания, проверка пакета, опорное показание и `decrease`, heartbeat и его проверка, статус связи шлюза, жизненный цикл прибора, отсчёт и расход по периодам, правила аномалий и состояния прибора; ошибки домена |
| `internal/service` | сценарии: регистрация, вход, первый админ, справочник типов, шлюзы и их ключи, приём пакетов, приборы (одобрение, статусы, показания, расход), аномалии |
| `internal/worker` | фоновый воркер сервера: `no_data`, очистка `gateway_batches` |
| `internal/auth` | пароли bcrypt, токены HS256 |
| `internal/sign` | HMAC-SHA256 для подписи запросов и ответов шлюзов |
| `internal/gateway` | симулятор шлюза: модельные часы, приборы и профили, буфер с показаниями «в отправке», файл буфера, HTTP-клиент с лимитом `-l`, worker pool отправки, heartbeat, счётчики (`atomic`), метрики `gopsutil` и `runtime`, состояние приборов (заряд, сигнал, ошибки) |
| `internal/retry` | повторы при обрыве связи с БД и с сервером (паузы 1/3/5 с) |
| `internal/storage` | интерфейсы репозиториев; `memory` — для тестов, `postgres` — пул pgx, миграции goose, репозитории; `storagetest` — общие контрактные тесты |
| `scripts/smoke.sh` | проверка запущенного стенда |
| `scripts/gateway-keys.sh` | регистрация двух шлюзов стенда, печать их ключей |
| `scripts/approve-devices.sh` | демо: одобрение всех `pending`-приборов на абонента `demo` |
| `scripts/demo-tariffs.sh` | демо: тарифы на подтипы приборов симулятора (кроме тепла) |
| `migrations` | SQL-миграции, встроены в бинарник |
