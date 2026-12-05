# Architecture

## Component layout

Standard layered architecture: HTTP depends on services, services depend on repositories, nothing depends back upward. `internal/models` and `internal/apperror` are shared vocabulary every layer can import without creating a cycle.

```mermaid
flowchart TB
    Client(["HTTP client"])

    subgraph HTTP["internal/handler + internal/middleware"]
        MW["Middleware chain:<br/>RequestID → Logging → Recovery → CORS → RateLimit → MaxBodySize"]
        Auth["RequireAuth<br/>(JWT, mutating routes only)"]
        Router["ServeMux<br/>(Go 1.22+ method+pattern routing)"]
        Handlers["Handlers<br/>(decode → validate → call one service method → respond)"]
    end

    subgraph Biz["internal/service"]
        AuthorSvc["AuthorService"]
        BookSvc["BookService"]
        BorrowerSvc["BorrowerService"]
        LoanSvc["LoanService<br/>(Borrow / Return / Renew / ReportLost — transactional)"]
    end

    subgraph Data["internal/repository"]
        Store["Store<br/>(bundles all repositories,<br/>WithinTx for cross-repo transactions)"]
        AuthorRepo["AuthorRepository"]
        BookRepo["BookRepository"]
        BorrowerRepo["BorrowerRepository"]
        LoanRepo["LoanRepository"]
    end

    DB[("SQLite<br/>(modernc.org/sqlite, pure Go)")]

    Client --> MW --> Auth --> Router --> Handlers
    Handlers --> AuthorSvc & BookSvc & BorrowerSvc & LoanSvc
    AuthorSvc & BookSvc & BorrowerSvc & LoanSvc --> Store
    Store --> AuthorRepo & BookRepo & BorrowerRepo & LoanRepo
    AuthorRepo & BookRepo & BorrowerRepo & LoanRepo --> DB

    Validator["internal/validator<br/>(struct-tag validation)"] -.-> Handlers
    AppError["internal/apperror<br/>(typed errors → HTTP status)"] -.-> Handlers
    AppError -.-> Biz
    AuthPkg["internal/auth<br/>(JWT + bcrypt)"] -.-> Auth
    AuthPkg -.-> Handlers
```

## Data model

```mermaid
erDiagram
    AUTHOR ||--o{ BOOK : writes
    BOOK ||--o{ LOAN : "has loan history"
    BORROWER ||--o{ LOAN : borrows

    AUTHOR {
        int64 id PK
        string name
        string bio
        datetime created_at
        datetime updated_at
    }
    BOOK {
        int64 id PK
        string isbn UK
        string title
        int64 author_id FK
        string genre
        int published_year
        int total_copies
        int available_copies "0 <= available <= total"
        datetime created_at
        datetime updated_at
    }
    BORROWER {
        int64 id PK
        string name
        string email UK
        string phone
        datetime membership_date
        datetime created_at
        datetime updated_at
    }
    LOAN {
        int64 id PK
        int64 book_id FK
        int64 borrower_id FK
        datetime borrowed_at
        datetime due_at
        datetime returned_at "nullable"
        datetime closed_at "nullable, set on lost-book closure"
        int64 version "optimistic-concurrency token"
        datetime created_at
    }
```

`LOAN` deliberately has no `status` column. Status (`active` / `overdue` / `returned` / `lost`) is *derived* — `models.Loan.Status(now)` computes it from `returned_at`, `closed_at`, and `due_at` every time, and `MarshalJSON` includes it in every API response. A stored status column would be redundant data that could drift from the timestamps that are the real source of truth; deriving it makes that class of bug structurally impossible. `closed_at` marks a loan closed as a **lost book**: it is a terminal state that no longer counts as active or overdue, and its copy is deliberately never credited back to `books.available_copies` because the physical book is gone.

`version` is the optimistic-concurrency token. Every state transition (renew / return / lost-book closure) runs a conditional `UPDATE ... WHERE id = ? AND returned_at IS NULL AND closed_at IS NULL AND version = ?` and bumps `version` on success. Transactions stay SQLite-`DEFERRED` (a read snapshot until their first write); if another request commits first, the loser either affects zero rows or is rejected by SQLite with `SQLITE_BUSY_SNAPSHOT` — both are mapped to a `409 Conflict`, never a `500`. This guarantees that two requests racing the same loan cannot both take effect, while sequential (non-overlapping) operations read the fresh version and proceed normally.

`AUTHOR.id` and `BOOK.id`/`BORROWER.id` are referenced with `ON DELETE RESTRICT` — you cannot delete an author who still has books, or a book/borrower with loan history. The API surfaces this as a `409 Conflict`, not a `500`.

## Request lifecycle

Every request — public or authenticated — flows through the same middleware chain. `RequireAuth` is the only middleware applied selectively, per-route, at registration time in `router.go` rather than globally.

```mermaid
sequenceDiagram
    participant C as Client
    participant MW as Middleware chain
    participant R as ServeMux
    participant H as Handler
    participant V as Validator
    participant S as Service
    participant Repo as Repository
    participant DB as SQLite

    C->>MW: HTTP request
    MW->>MW: assign/forward X-Request-ID
    MW->>MW: (if mutating route) verify JWT
    MW->>R: route by method + path pattern
    R->>H: dispatch
    H->>V: decode JSON body into DTO, validate tags
    alt validation fails
        V-->>H: apperror.Validation (field map)
        H-->>C: 400 {"error": {"code": "validation_error", "fields": {...}}}
    else valid
        H->>S: call exactly one service method
        S->>Repo: repository call(s)
        Repo->>DB: SQL
        DB-->>Repo: rows / result
        Repo-->>S: domain model or apperror
        S-->>H: domain model or apperror
        H-->>C: 200/201/204 {"data": ...} or mapped error status
    end
    MW->>MW: log method, path, status, duration, request ID
```

## Borrow / return — the one multi-step transaction in the system

This is the only place two repositories are written together, so it's the only place `Store.WithinTx` is used. Both steps commit or neither does.

```mermaid
sequenceDiagram
    participant H as LoanHandler
    participant LS as LoanService
    participant Store as Store.WithinTx
    participant BookRepo
    participant LoanRepo
    participant DB as SQLite

    H->>LS: Borrow(bookID, borrowerID, period)
    LS->>Store: WithinTx(fn)
    activate Store
    Store->>BookRepo: GetByID(bookID) — exists?
    Store->>LoanRepo: (via BorrowerRepo) GetByID(borrowerID) — exists?
    Store->>BookRepo: DecrementAvailable(bookID)
    Note over BookRepo,DB: UPDATE books SET available_copies = available_copies - 1<br/>WHERE id = ? AND available_copies > 0
    alt 0 rows affected (no copies left)
        BookRepo-->>Store: ErrNoCopiesAvailable
        Store->>DB: ROLLBACK
        Store-->>LS: apperror.Conflict
    else copy claimed
        Store->>LoanRepo: Create(loan)
        LoanRepo->>DB: INSERT INTO loans (...)
        Store->>DB: COMMIT
        Store-->>LS: *models.Loan (joined w/ book title, borrower name)
    end
    deactivate Store
    LS-->>H: loan or apperror
```

The `available_copies > 0` condition living inside the `UPDATE`'s `WHERE` clause — not a separate `SELECT` followed by an `UPDATE` — is what makes this safe under concurrent borrow requests for the last copy of a title: two simultaneous transactions racing for the same row can't both succeed, because SQLite serializes writes to a row and the loser's `UPDATE` genuinely affects 0 rows rather than corrupting the count to `-1`. `TestLoanService_Borrow_NoCopiesAvailable` in `internal/service` asserts exactly this: `available_copies` reads `0`, never negative, after a failed second borrow.

Return is the mirror image: `MarkReturned` only affects a row that is still open **and** still at the `version` the caller read (`WHERE returned_at IS NULL AND closed_at IS NULL AND version = ?`), then `IncrementAvailable` releases the copy, both inside the same `WithinTx`. A second return, a return of a closed (lost) loan, or a return that lost a concurrency race affects zero rows (or trips the stale-snapshot check) and is mapped to `409`, so `available_copies` is never double-credited.

### Renew and lost-book closure — the optimistic-concurrency transitions

Both new operations hang off the same loan resource and reuse the identical transaction + copy-count machinery:

- **Renew** (`POST /api/v1/loans/{id}/renew`) only applies to a loan that is open *and* not yet overdue. It recomputes `due_at` from the current time (the default period is 14 days, overridable per request) and leaves `available_copies` untouched — the copy stays claimed and the loan stays active. Renewing a returned, overdue, or closed loan is rejected with `409` before any write.
- **Report lost** (`POST /api/v1/loans/{id}/report-lost`) closes an open loan by setting `closed_at`, producing the terminal derived status `lost`. It deliberately never increments `available_copies`: the lost copy stays out of the pool. Closing an already-returned or already-closed loan is a `409`.

Each transition is a compare-and-swap on the loan row's `version` plus its open-state timestamps, and each successful transition bumps `version`. Because transactions are `DEFERRED`, two requests that read the same loan snapshot cannot both commit: the first writer advances `version` (and/or sets a terminal timestamp), and the second's conditional `UPDATE` matches no row — or SQLite rejects its now-stale write with `SQLITE_BUSY_SNAPSHOT`, which `repository.IsSnapshotConflict` recognizes and the service returns as a `409`. The entire multi-statement operation runs in one `Store.WithinTx`, so on any failure the loan state and the book's copy count roll back together. The deterministic two-transaction form of this guarantee is asserted in `TestLoanRepository_OCC_*`; service- and HTTP-level tests assert the same contract under goroutine contention on both the single-connection (production) and multi-connection pools.
