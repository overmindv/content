# content

`content` — базовый Go-сервис контента Overmindv. Сейчас он содержит MVP-модель для самостоятельных контентных документов: статьи, конспекты, теорию и summary в Markdown/Typst.

## На данный момент это базовая модель

Сервис сделан на основе шаблона.

Интеграции с другими сервисами пока не добавлены: `content` не знает про вузы, курсы, темы, пользователей, роли, задания, обсуждения и review workflow.

Архитектура домена может меняться по мере уточнения требований.

## Что уже есть

- `cmd/content/main.go` как единая точка входа.
- `api/content/content.proto` с базовым CRUD-контрактом для content items.
- `pkg/api/content/` содержит сгенерированный Go-клиент.
- `internal/app/content/` для transport-layer и runtime.
- `internal/pkg/service/` для бизнес-логики.
- `internal/pkg/store/postgres/` для работы с PostgreSQL.
- `internal/pkg/kafka/` для публикации событий.
- `migrations/schema` и `migrations/seeds` через goose для `content_items`, `content_revisions`, `tags`, `content_tags`, `content_assets`.
- `tests/component/` для компонентных тестов с реальной БД.
- `.github/workflows/ci.yaml`, `.golangci.yml`, `Dockerfile`, `docker-compose.yaml`, `Makefile`.

## Структура

```text
.
├── api/content/              # proto-контракт текущего сервиса
├── cmd/content/              # main
├── docs/                              # документация и примеры вызовов
├── internal/
│   ├── app/content/          # gRPC handlers, HTTP probes, runtime
│   ├── app/content/mapper/   # proto -> dto/domain
│   ├── config/                        # конфиг по env
│   ├── dto/                           # transport DTO
│   ├── mock/                          # generated mocks
│   ├── pb/pg/<other-service>/         # proto / generated clients других сервисов
│   └── pkg/
│       ├── domain/                        # доменные структуры
│       ├── kafka/                         # publisher и event envelope
│       ├── logger/                        # инициализация логгера
│       ├── mapper/                        # место для shared мапперов
│       ├── metrics/                       # Prometheus metrics
│       ├── service/                       # use cases и adapters to external services
│       ├── singleton/                     # process-wide dependencies
│       ├── statemachine/                  # опциональные state transitions
│       ├── store/postgres/                # postgres store
│       └── validator/                     # input validation
├── migrations/
│   ├── schema/                        # schema migrations через goose
│   └── seeds/                         # seed migrations через goose
├── pkg/api/content/                  # Go-клиент gRPC
└── tests/
    ├── builders/                      # test builders
    ├── component/                     # component tests
    └── scripts/                       # test helper scripts
```

## Быстрый старт

```bash
cp .env.example .env
docker compose up --build
```

По умолчанию сервис поднимает:

- HTTP: `:8080`
- gRPC: `:9090`
- PostgreSQL 18: `localhost:5432`
- Kafka: `localhost:9092`

Проверка:

```bash
curl http://localhost:8080/health
curl http://localhost:8080/ready
```

Миграции нужны для CRUD-методов `ContentItem`, но не для health/readiness.

## Команды

```bash
make help
make test
make ctest COMPONENT_TEST_DSN="$CONTENT_TEST_DSN"
make generate
make mocks
make db-status
make db-up
make db-down
make db-create MIGRATION_NAME=add_orders
make db-seed
make env-up
make env-down
make run
```

## HTTP endpoints

Внутренний [источник редакторских баллов](docs/editorial-scores.md) выдает
рейтинг по теме для подбора рецензентов. Включается отдельно для пилота,
не меняет допуски Users и учебные баллы.

- `GET /`
- `GET /health`
- `GET /ready`
- `GET /metrics`

Подробные примеры лежат в [docs/endpoints.md](github.com/overmindv/content/docs/endpoints.md).


## Jet в хранилище Content

Jet и CLI закреплены в `go.mod` на `v2.15.0`. Генератор читает live-схему
PostgreSQL после миграций `migrations/schema`. Content использует PostgreSQL 18
в CI и в выделенной локальной базе для генерации.

```bash
make jet-db
export JET_DATABASE_DSN='postgres://content_jet_test@127.0.0.1:55448/content_jet_test?sslmode=disable'
make jet-generate
make jet-check
```

`make jet-db` поднимает отдельный Compose-сервис на loopback и применяет только
миграции схемы. `JET_DATABASE_DSN` задаёт подключение для чтения схемы в командах
генерации и проверки. Оба сценария используют временный каталог, проверяют
целевой путь и защищают посторонние файлы и симлинки. `jet-check` сравнивает
результат с текущими моделями. При необходимости можно указать `JET_SCHEMA`
(по умолчанию `public`) и `JET_OUTPUT_DIR` для проверки отдельного каталога.

Сгенерированные модели и таблицы лежат в `internal/adapter/postgres/generated`.
Путь не зависит от имени БД. После изменения миграций запусти генерацию и
`make jet-check`, затем закоммить результат генерации. CI проверяет расхождения
на базе, мигрированной из репозитория.

Запросы используют таблицы с `FromSchema("")`, чтобы сохранить поиск через
`search_path`. Jet собирает SQL и параметры. Запросы выполняет pgx с
существующим порядком `Scan`, транзакциями и блокировками. Фиксированные части
предикатов частичных индексов остаются SQL-литералами.

Узкие PostgreSQL-выражения используют `pg.Func`, `pg.CustomExpression` или
типизированные `pg.Raw*`. Среди них `ILIKE`, скалярные и массивные подзапросы,
агрегаты с `DISTINCT / ORDER BY`, интервалы и приведения UUID, массивов и JSONB.
Параметры передаются драйверу отдельно от SQL. В backfill сохраняются
служебные команды `SET LOCAL` для таймаутов транзакции.

[Общая конвенция Jet](https://github.com/overmindv/docs/blob/main/architecture/jet-generation.md)
