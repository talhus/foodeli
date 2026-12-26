# Foodeli

## Live Demo
**Live App:** https://foodeli.talhus.dev — Full-stack food delivery marketplace (Go Modular Monolith + Next.js) with live checkout integrated into [TyrFintech](https://tyraft.talhus.dev).

**Quick Try (30s):**
- Open the Sign In modal and use **1-Click Access** (`customer@foodeli.fi`, `merchant@foodeli.fi`, or `admin@foodeli.fi` — password `password123`).
- Add menu items from a restaurant to your cart and open **Checkout**.
- Pay via **TyrFintech Hosted Checkout** or **Direct Card** (pre-filled test card `5555444433332222`, `12/28`, CVV `123`) and watch real-time order updates via SSE.

---

Foodeli is a full-stack food delivery and marketplace platform built with a Go Modular Monolith backend and a Next.js (App Router) TypeScript frontend. The architecture prioritizes domain isolation, minor-unit financial precision, transactional event reliability via the Outbox Pattern, real-time notifications over Server-Sent Events (SSE), and B2B payment gateway integration with TyrFintech.

---

## Architecture Overview

```mermaid
flowchart TD
    Browser["Web Client (Next.js 14 / TypeScript)"]
    API["Foodeli Core API (Go / Gin Modular Monolith)"]
    PG["PostgreSQL 16 (Domain Data & Outbox Events)"]
    Redis["Redis 7 (Ephemeral Cart & Lua Rate Limiter)"]
    Relay["Outbox Relay Worker (SKIP LOCKED)"]
    MQ["RabbitMQ 3 (Topic Exchange: foodeli.events)"]
    Consumer["Notification Consumer"]
    Hub["NotificationHub (In-Memory RWMutex)"]
    Tyr["TyrFintech B2B Payment Gateway"]

    Browser -->|"REST / JWT / Cookies"| API
    API -->|"ACID Transactions"| PG
    API -->|"Cart TTL & Sliding Window"| Redis
    API -->|"Checkout Session & Charges"| Tyr
    Tyr -->|"Server-to-Server Webhook"| API
    PG -->|"Poll Every 500ms"| Relay
    Relay -->|"Publish Events"| MQ
    MQ -->|"Manual ACK"| Consumer
    Consumer -->|"Dispatch Event"| Hub
    Hub -->|"SSE Stream (/notifications/stream)"| Browser
```

---

## Hosted Checkout and Real-Time Settlement Flow

```mermaid
sequenceDiagram
    autonumber
    participant U as Customer
    participant W as Foodeli Web
    participant A as Foodeli API
    participant T as TyrFintech Gateway
    participant DB as PostgreSQL
    participant R as Relay Worker
    participant Q as RabbitMQ
    participant N as NotificationHub (SSE)

    U->>W: Click Pay with TyrFintech
    W->>A: POST /api/v1/payments/checkout-session
    A->>T: POST /api/v1/checkout/sessions
    T-->>A: session_id and checkout_url
    A->>DB: Save PENDING payment record
    A-->>W: Return checkout_url
    W->>T: Redirect customer to hosted checkout
    U->>T: Authorize payment
    par Browser Redirect
        T-->>W: Redirect to /orders/callback?status=SUCCEEDED
    and Asynchronous Settlement
        T->>A: POST /api/v1/webhooks/tyrfintech
        A->>DB: Idempotency check, mark order CONFIRMED, save payment
        A->>DB: Persist payment.succeeded in outbox_events
        R->>DB: Fetch pending events (FOR UPDATE SKIP LOCKED)
        R->>Q: Publish payment.succeeded
        Q->>N: Consume event and send to user channel
        N-->>W: Push SSE message (auto-refresh orders & toast)
    end
```

---

## Order Lifecycle State Machine

Transitions are enforced in `services/order/service.go` (`isValidTransition`), preventing illegal jumps such as moving a `PENDING` order directly to `DELIVERED` or mutating terminal states.

```mermaid
stateDiagram-v2
    [*] --> PENDING
    PENDING --> CONFIRMED : Payment succeeded
    PENDING --> CANCELLED : Cancelled
    CONFIRMED --> PREPARING : Merchant starts preparing
    CONFIRMED --> CANCELLED : Cancelled
    PREPARING --> DELIVERED : Order delivered
    PREPARING --> CANCELLED : Cancelled
    DELIVERED --> [*]
    CANCELLED --> [*]
```

---

## Core Engineering Principles

- Modular Monolith Architecture: Business domains (`auth`, `store`, `product`, `order`, `payment`, `cart`, `notification`) live in isolated packages under `services/` with dedicated models, repositories, services, and HTTP handlers.
- Consumer-Driven Interfaces: Services communicate through narrow interfaces (`StoreChecker`, `ProductChecker`, `OrderManager`, `EventPublisher`) rather than cross-domain repository coupling, keeping future microservice extraction straightforward.
- Financial Precision: Monetary values are represented in minor units (`int64` cents, EUR) throughout PostgreSQL columns, Go structs, and JSON contracts to avoid floating-point rounding errors.
- Application-Level UUIDs: Entity identifiers are generated in Go (`uuid.New()`) rather than relying on database default functions.
- Atomic Stock Deduction: Order creation deducts inventory atomically within the same PostgreSQL transaction (`UPDATE products SET stock = stock - $1 WHERE id = $2 AND stock >= $1 AND deleted_at IS NULL`) to prevent overselling under concurrent requests.
- Transactional Outbox Pattern: `order.created` events are inserted into `outbox_events` in the same ACID transaction as the order record, and a background relay worker polls with `SELECT ... FOR UPDATE SKIP LOCKED` and retries up to `MaxRetries` (5) before marking `FAILED`. Direct duplicate fast-path publishes are disabled whenever the Outbox repository is active (`order` and `payment` services).
- Real-Time Notifications (SSE): A thread-safe `NotificationHub` manages per-user buffered channels (`chan []byte`, size 16) with non-blocking fan-out so slow clients never stall other connections. `http.Server.WriteTimeout` is disabled (`0`) for long-lived streams, and `AuthMiddleware` supports `?token=` fallback because browser `EventSource` cannot send custom `Authorization` headers.
- Dual Payment Gateways & Idempotent Webhooks: Strategy-based `PaymentGateway` interface supports `MockGateway` and `TyrFintechGateway` via `MultiGateway`. In production (`SERVER_ENV=production`), `MultiGateway` disables silent fallback to `MockGateway` so unreachable external gateway errors surface explicitly. Direct card charges send unique `Idempotency-Key` headers, and webhook processing skips already-settled payments (`SUCCESS`) while falling back to the stored `ord.TotalAmount` if an incoming payload omits the amount.
- CORS Allowlist & Exposed Pagination Headers: `CORS_ALLOWED_ORIGINS` enforces explicit origin matching with `Vary: Origin`, `Access-Control-Allow-Credentials: true`, and `Access-Control-Expose-Headers: X-Total-Count, X-Page, X-Limit, X-Total-Pages`.
- Distributed Rate Limiting: Atomic Redis Lua scripts enforce per-IP rate limits on sensitive public endpoints (`/api/v1/auth/login`, `/api/v1/auth/register`, `/api/v1/webhooks/tyrfintech`) with fail-open resilience and standard `X-RateLimit-*` / `Retry-After` headers.
- Ephemeral Single-Store Cart: Redis stores user carts with a 7-day TTL, enforces single-store integrity (with explicit `force=true` replacement), and converts carts into orders via `POST /api/v1/cart/checkout`.
- Pagination: `GET /api/v1/orders/customer/mine`, `GET /api/v1/orders/merchant/mine`, and `GET /api/v1/stores` support `page` and `limit` query parameters with bounds clamping and return `X-Total-Count`, `X-Page`, `X-Limit`, and `X-Total-Pages` headers.

---

## Technology Stack

### Backend
- Language: Go (`go 1.26.4` in `go.mod`)
- HTTP Framework: Gin
- Database: PostgreSQL 16 (`pgxpool` v5)
- Cache & Rate Limiting: Redis 7 (`go-redis` v9, Lua scripting)
- Message Broker: RabbitMQ 3 (`amqp091-go`, Topic Exchange `foodeli.events`)
- Authentication: JWT (HMAC-SHA256) with `Authorization: Bearer`, `accessToken` HttpOnly cookie, and `?token=` SSE fallback; bcrypt password hashing
- Documentation: Swagger / OpenAPI 2.0 (`swag`, `gin-swagger`)

### Frontend
- Framework: Next.js 14 (App Router, `output: "standalone"`)
- Language: TypeScript 5
- Styling: Tailwind CSS
- State Management: Zustand (persisted auth store + cart store)
- UI Components: shadcn/ui primitives, Lucide icons, Sonner toast notifications
- Real-Time Client: Native browser `EventSource` hook (`useNotifications`) dispatching `foodeli:notification` events for automatic page refresh

### Infrastructure & Deployment
- Backend Image: Multi-stage Alpine container running as unprivileged `appuser`
- Frontend Image: Multi-stage standalone Next.js container running as unprivileged `nextjs`
- Orchestration: Docker Compose with health checks (`pg_isready`, `redis-cli ping`, `rabbitmq-diagnostics ping`) and automated schema/seed initialization

---

## Directory Structure

```text
foodeli/
├── cmd/
│   └── api/
│       ├── app.go              # Infrastructure wiring, server timeouts, background workers
│       ├── main.go             # Application entrypoint and Swagger metadata
│       └── router.go           # Route registration, CORS, and rate limiter wiring
├── docs/                       # Generated OpenAPI/Swagger artifacts
├── migrations/
│   ├── 000001_init_schema.up.sql
│   ├── 000001_init_schema.down.sql
│   ├── seed_finland_data.sql
│   └── create_admin_user.sql
├── platform/
│   ├── config/                 # Environment variable loader
│   ├── database/               # PostgreSQL pgxpool setup
│   ├── events/                 # Shared domain event contracts
│   ├── middleware/             # JWT auth, RBAC, and Redis Lua rate limiter
│   ├── outbox/                 # Transactional Outbox repository and relay worker
│   ├── rabbitmq/               # RabbitMQ client and topic exchange wrapper
│   ├── redis/                  # Redis client initialization
│   └── response/               # Standard JSON API response envelopes
├── services/
│   ├── auth/                   # Registration, login, logout, profile
│   ├── cart/                   # Redis-backed single-store cart
│   ├── notification/           # SSE Hub, HTTP stream handler, RabbitMQ consumer
│   ├── order/                  # Order creation, stock deduction, state machine, pagination
│   ├── payment/                # Mock & TyrFintech gateways, hosted checkout, webhooks
│   ├── product/                # Catalog CRUD and soft deletes
│   └── store/                  # Store management, 1-to-1 merchant guard, menu listing
├── web/
│   ├── src/
│   │   ├── app/                # Next.js App Router pages (/, /orders, /merchant, /admin)
│   │   ├── components/         # Feature UI components and page shells
│   │   ├── hooks/              # useNotifications SSE hook
│   │   ├── lib/                # API client and formatting helpers
│   │   ├── store/              # Zustand stores (auth, cart)
│   │   └── types/              # TypeScript API types
│   ├── Dockerfile              # Standalone Next.js multi-stage build
│   └── next.config.mjs         # output: "standalone"
├── Dockerfile                  # Go API multi-stage build
├── docker-compose.prod.yml     # Production orchestration
├── docker-compose.yml          # Local infrastructure dependencies
├── .env.example                # Environment variable template
├── go.mod
├── go.sum
└── README.md
```

---

## Key API Routes

| Domain | Method | Route | Access | Notes |
| :--- | :--- | :--- | :--- | :--- |
| Health | GET | `/health` | Public | Container health check |
| Docs | GET | `/swagger/*any` | Public | Swagger UI |
| Auth | POST | `/api/v1/auth/register` | Public | Rate limited (5 req / 10m) |
| Auth | POST | `/api/v1/auth/login` | Public | Rate limited (5 req / 1m) |
| Auth | GET | `/api/v1/auth/me` | Authenticated | Current user profile |
| Auth | POST | `/api/v1/auth/logout` | Public | Clears `accessToken` cookie |
| Stores | GET | `/api/v1/stores` | Public | Paginated (`page`, `limit`) |
| Stores | POST | `/api/v1/stores` | Merchant / Admin | 1 store per merchant |
| Products | GET | `/api/v1/products/store/:storeId` | Public | Store catalog |
| Products | POST / PUT / DELETE | `/api/v1/products` | Authenticated | Merchant-scoped CRUD, soft delete |
| Cart | GET / POST / PUT / DELETE | `/api/v1/cart*` | Customer | Redis-backed, single-store rule |
| Cart | POST | `/api/v1/cart/checkout` | Customer | Converts cart to order |
| Orders | POST | `/api/v1/orders` | Customer | Atomic stock + outbox event |
| Orders | GET | `/api/v1/orders/customer/mine` | Customer | Paginated |
| Orders | GET | `/api/v1/orders/merchant/mine` | Merchant | Paginated |
| Orders | PATCH | `/api/v1/orders/:id/status` | Merchant | State machine enforced |
| Payments | POST | `/api/v1/payments/process` | Customer | Direct charge (`402` on decline) |
| Payments | POST | `/api/v1/payments/checkout-session` | Customer | Hosted checkout URL |
| Webhooks | POST | `/api/v1/webhooks/tyrfintech` | Public (S2S) | Rate limited (30 req / 1m), idempotent |
| Notifications | GET | `/api/v1/notifications/stream` | Authenticated | SSE stream (supports `?token=`) |

---

## Production Deployment (Docker Compose)

1. Clone the repository and prepare environment variables:
   ```bash
   git clone <repository-url>
   cd foodeli
   cp .env.example .env
   ```
   Fill in strong values for `POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_DB`, `RABBITMQ_USER`, `RABBITMQ_PASS`, `JWT_SECRET`, and `TYRFINTECH_API_KEY` in `.env`. `docker-compose.prod.yml` automatically wires container-internal `postgres`, `redis`, and `rabbitmq` hostnames, keeps zero hardcoded secrets, and supports custom production domains via `CORS_ALLOWED_ORIGINS`, `NEXT_PUBLIC_API_URL`, `TYRFINTECH_URL`, `TYRFINTECH_CALLBACK_URL`, and `TYRFINTECH_WEBHOOK_URL`.

2. Build and launch all services:
   ```bash
   docker compose -f docker-compose.prod.yml up -d --build
   ```
   Rebuild the `web` service with `--build` whenever `NEXT_PUBLIC_API_URL` changes because Next.js embeds public environment variables at build time.

3. Verify service health:
   ```bash
   docker compose -f docker-compose.prod.yml ps
   curl http://localhost:8080/health
   ```

4. Reverse Proxy Note (Nginx / Caddy):
   When serving `/api/v1/notifications/stream` behind Nginx, disable buffering (`proxy_buffering off;`) and set an extended `proxy_read_timeout` (for example `3600s`) so long-lived Server-Sent Events connections remain open without stalling.

Default exposed ports (configurable via `.env`):
- Web Frontend: `http://localhost:3000`
- Core API: `http://localhost:8080`
- Swagger UI: `http://localhost:8080/swagger/index.html`
- RabbitMQ Management: `http://localhost:15672`

---

## Local Development

1. Start infrastructure services:
   ```bash
   docker compose up -d postgres redis rabbitmq
   ```

2. Apply schema and seed data (Finnish test restaurants, products, and demo accounts):
   ```bash
   docker exec -i foodeli-postgres psql -U foodeli -d foodeli_db < migrations/000001_init_schema.up.sql
   docker exec -i foodeli-postgres psql -U foodeli -d foodeli_db < migrations/seed_finland_data.sql
   docker exec -i foodeli-postgres psql -U foodeli -d foodeli_db < migrations/create_admin_user.sql
   ```

3. Run the backend API:
   ```bash
   go run ./cmd/api
   ```

4. Run the frontend dev server:
   ```bash
   cd web
   npm install
   npm run dev
   ```

---

## Testing

Run the full Go test suite with the race detector and coverage summary:
```bash
go test -race -cover ./cmd/... ./platform/... ./services/...
```

Verify frontend linting and TypeScript types:
```bash
cd web && npm run lint && npx tsc --noEmit
```

Regenerate OpenAPI documentation after changing handler annotations:
```bash
swag init -g cmd/api/main.go -o docs
```
