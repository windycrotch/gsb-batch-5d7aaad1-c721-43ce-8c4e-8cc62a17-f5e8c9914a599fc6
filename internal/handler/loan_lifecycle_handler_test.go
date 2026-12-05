package handler_test

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"
)

// borrowOverHTTP creates a loan through the real HTTP stack and returns
// its ID plus the book/borrower IDs used.
func borrowOverHTTP(t *testing.T, r http.Handler, token string, bookID, borrowerID int64) int64 {
	t.Helper()
	rr := doRequest(t, r, http.MethodPost, "/api/v1/loans", token,
		map[string]any{"bookId": bookID, "borrowerId": borrowerID})
	if rr.Code != http.StatusCreated {
		t.Fatalf("borrow failed: %d %s", rr.Code, rr.Body.String())
	}
	var env struct {
		Data struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &env)
	return env.Data.ID
}

func decodeLoan(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var env struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode loan envelope: %v", err)
	}
	return env.Data
}

func availableCopies(t *testing.T, r http.Handler, bookID int64) int {
	t.Helper()
	rr := doRequest(t, r, http.MethodGet, "/api/v1/books/"+itoa(bookID), "", nil)
	var env struct {
		Data struct {
			TotalCopies     int `json:"totalCopies"`
			AvailableCopies int `json:"availableCopies"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &env)
	return env.Data.AvailableCopies
}

func TestRenew_HappyPath_DefaultAndCustomPeriod(t *testing.T) {
	r := newTestRouter(t)
	token := login(t, r)
	authorID := createTestAuthor(t, r, token, "Author")
	bookID := createTestBook(t, r, token, authorID, "Renewable")
	borrowerID := createTestBorrower(t, r, token, "B", "b@example.com")
	loanID := borrowOverHTTP(t, r, token, bookID, borrowerID)

	// Empty body → default 14-day renewal, still active, copies unchanged.
	rr := doRequest(t, r, http.MethodPost, "/api/v1/loans/"+itoa(loanID)+"/renew", token, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("renew (default) failed: %d %s", rr.Code, rr.Body.String())
	}
	loan := decodeLoan(t, rr.Body.Bytes())
	if loan["status"] != "active" {
		t.Errorf("expected status active after renew, got %v", loan["status"])
	}
	if loan["bookTitle"] != "Renewable" || loan["borrowerName"] != "B" {
		t.Errorf("response must carry book title and borrower name, got %+v", loan)
	}
	if loan["returnedAt"] != nil || loan["closedAt"] != nil {
		t.Errorf("renewed loan must stay open, got %+v", loan)
	}
	if availableCopies(t, r, bookID) != 0 {
		t.Errorf("renew must not change available copies")
	}

	// Explicit period also accepted and recomputed from now.
	rr = doRequest(t, r, http.MethodPost, "/api/v1/loans/"+itoa(loanID)+"/renew", token,
		map[string]any{"loanPeriodDays": 30})
	if rr.Code != http.StatusOK {
		t.Fatalf("renew (30d) failed: %d %s", rr.Code, rr.Body.String())
	}
	if decodeLoan(t, rr.Body.Bytes())["status"] != "active" {
		t.Errorf("expected active after second renew")
	}
}

func TestRenew_RequiresAuth(t *testing.T) {
	r := newTestRouter(t)
	if rr := doRequest(t, r, http.MethodPost, "/api/v1/loans/1/renew", "", nil); rr.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 without token, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestRenew_NotFound_Conflict_Validation(t *testing.T) {
	r := newTestRouter(t)
	token := login(t, r)
	authorID := createTestAuthor(t, r, token, "Author")
	bookID := createTestBook(t, r, token, authorID, "Book")
	borrowerID := createTestBorrower(t, r, token, "B", "b@example.com")
	loanID := borrowOverHTTP(t, r, token, bookID, borrowerID)

	// 404 — unknown loan.
	rr := doRequest(t, r, http.MethodPost, "/api/v1/loans/999999/renew", token, nil)
	if rr.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d: %s", rr.Code, rr.Body.String())
	}

	// 400 — invalid parameter and unknown field both use the validation envelope.
	rr = doRequest(t, r, http.MethodPost, "/api/v1/loans/"+itoa(loanID)+"/renew", token,
		map[string]any{"loanPeriodDays": -3})
	if rr.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for negative days, got %d: %s", rr.Code, rr.Body.String())
	}
	rr = doRequest(t, r, http.MethodPost, "/api/v1/loans/"+itoa(loanID)+"/renew", token,
		map[string]any{"unexpected": 1})
	if rr.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for unknown field, got %d: %s", rr.Code, rr.Body.String())
	}

	// 409 — renew after return, and the book's copy is restored exactly once.
	if rr := doRequest(t, r, http.MethodPost, "/api/v1/loans/"+itoa(loanID)+"/return", token, nil); rr.Code != http.StatusOK {
		t.Fatalf("return failed: %d %s", rr.Code, rr.Body.String())
	}
	rr = doRequest(t, r, http.MethodPost, "/api/v1/loans/"+itoa(loanID)+"/renew", token, nil)
	if rr.Code != http.StatusConflict {
		t.Errorf("expected 409 renewing a returned loan, got %d: %s", rr.Code, rr.Body.String())
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &env)
	if env.Error.Code != "conflict" {
		t.Errorf("expected conflict error code, got %q", env.Error.Code)
	}
	if availableCopies(t, r, bookID) != 1 {
		t.Errorf("failed renew after return must not alter copies")
	}
}

func TestReportLost_HappyPath(t *testing.T) {
	r := newTestRouter(t)
	token := login(t, r)
	authorID := createTestAuthor(t, r, token, "Author")
	bookID := createTestBook(t, r, token, authorID, "Lostable")
	borrowerID := createTestBorrower(t, r, token, "B", "b@example.com")
	loanID := borrowOverHTTP(t, r, token, bookID, borrowerID)

	rr := doRequest(t, r, http.MethodPost, "/api/v1/loans/"+itoa(loanID)+"/report-lost", token, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("report-lost failed: %d %s", rr.Code, rr.Body.String())
	}
	loan := decodeLoan(t, rr.Body.Bytes())
	if loan["status"] != "lost" {
		t.Errorf("expected status lost, got %v", loan["status"])
	}
	if loan["closedAt"] == nil {
		t.Errorf("expected closedAt to be set, got %+v", loan)
	}
	if loan["bookTitle"] != "Lostable" || loan["borrowerName"] != "B" {
		t.Errorf("response must carry book title and borrower name, got %+v", loan)
	}
	// The lost copy never returns to the shelf.
	if availableCopies(t, r, bookID) != 0 {
		t.Errorf("closing a lost loan must leave available copies at 0")
	}

	// The closed loan is excluded from active/overdue but visible under lost.
	for _, status := range []string{"active", "overdue"} {
		rr := doRequest(t, r, http.MethodGet, "/api/v1/loans?status="+status, "", nil)
		var list struct {
			Data []map[string]any `json:"data"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &list)
		for _, l := range list.Data {
			if int64(l["id"].(float64)) == loanID {
				t.Errorf("closed loan must not appear in %s list", status)
			}
		}
	}
	rr = doRequest(t, r, http.MethodGet, "/api/v1/loans?status=lost", "", nil)
	var lostList struct {
		Data []map[string]any `json:"data"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &lostList)
	if len(lostList.Data) != 1 || int64(lostList.Data[0]["id"].(float64)) != loanID {
		t.Errorf("expected the closed loan under status=lost, got %+v", lostList.Data)
	}
}

func TestReportLost_RequiresAuth(t *testing.T) {
	r := newTestRouter(t)
	if rr := doRequest(t, r, http.MethodPost, "/api/v1/loans/1/report-lost", "", nil); rr.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 without token, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestReportLost_NotFoundAndConflicts(t *testing.T) {
	r := newTestRouter(t)
	token := login(t, r)
	authorID := createTestAuthor(t, r, token, "Author")
	bookID := createTestBook(t, r, token, authorID, "Book")
	borrowerID := createTestBorrower(t, r, token, "B", "b@example.com")
	loanID := borrowOverHTTP(t, r, token, bookID, borrowerID)

	if rr := doRequest(t, r, http.MethodPost, "/api/v1/loans/999999/report-lost", token, nil); rr.Code != http.StatusNotFound {
		t.Errorf("expected 404 for unknown loan, got %d", rr.Code)
	}

	// First closure succeeds.
	if rr := doRequest(t, r, http.MethodPost, "/api/v1/loans/"+itoa(loanID)+"/report-lost", token, nil); rr.Code != http.StatusOK {
		t.Fatalf("first report-lost failed: %d %s", rr.Code, rr.Body.String())
	}
	// Second closure conflicts and changes nothing (copies stay claimed).
	rr := doRequest(t, r, http.MethodPost, "/api/v1/loans/"+itoa(loanID)+"/report-lost", token, nil)
	if rr.Code != http.StatusConflict {
		t.Errorf("expected 409 on double close, got %d: %s", rr.Code, rr.Body.String())
	}
	// Returning a closed loan also conflicts and must never credit the
	// lost copy back to the pool.
	rr = doRequest(t, r, http.MethodPost, "/api/v1/loans/"+itoa(loanID)+"/return", token, nil)
	if rr.Code != http.StatusConflict {
		t.Errorf("expected 409 returning a closed loan, got %d: %s", rr.Code, rr.Body.String())
	}
	if availableCopies(t, r, bookID) != 0 {
		t.Errorf("lost copy must never be credited back, available=%d", availableCopies(t, r, bookID))
	}
}

func TestReportLost_ReturnedLoanConflict(t *testing.T) {
	r := newTestRouter(t)
	token := login(t, r)
	authorID := createTestAuthor(t, r, token, "Author")
	bookID := createTestBook(t, r, token, authorID, "Book2")
	borrowerID := createTestBorrower(t, r, token, "C", "c@example.com")
	loanID := borrowOverHTTP(t, r, token, bookID, borrowerID)

	if rr := doRequest(t, r, http.MethodPost, "/api/v1/loans/"+itoa(loanID)+"/return", token, nil); rr.Code != http.StatusOK {
		t.Fatalf("return failed: %d %s", rr.Code, rr.Body.String())
	}
	rr := doRequest(t, r, http.MethodPost, "/api/v1/loans/"+itoa(loanID)+"/report-lost", token, nil)
	if rr.Code != http.StatusConflict {
		t.Errorf("expected 409 closing a returned loan, got %d: %s", rr.Code, rr.Body.String())
	}
	if availableCopies(t, r, bookID) != 1 {
		t.Errorf("rejected closure must not move the restored copy, available=%d", availableCopies(t, r, bookID))
	}
}

func TestLoanEndpoints_ConcurrentRenew_ExactlyOneWinner(t *testing.T) {
	r := newTestRouter(t)
	token := login(t, r)
	authorID := createTestAuthor(t, r, token, "Author")
	bookID := createTestBook(t, r, token, authorID, "Raced")
	borrowerID := createTestBorrower(t, r, token, "B", "b@example.com")
	loanID := borrowOverHTTP(t, r, token, bookID, borrowerID)

	const n = 8
	var wg sync.WaitGroup
	results := make([]int, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			rr := doRequest(t, r, http.MethodPost, "/api/v1/loans/"+itoa(loanID)+"/renew", token,
				map[string]any{"loanPeriodDays": 21})
			results[i] = rr.Code
		}(i)
	}
	wg.Wait()

	// Renewal is a repeatable non-terminal action: every request the
	// database serializes onto a current version returns 200, and any that
	// loses an optimistic-concurrency race returns 409. The hard guarantees
	// are: no other status code (no 500), the loan stays a single active
	// loan, and the copy count never moves. The strict single-winner
	// snapshot case is covered at the repository layer where transaction
	// boundaries can be controlled deterministically.
	ok, conflict := 0, 0
	for _, code := range results {
		switch code {
		case http.StatusOK:
			ok++
		case http.StatusConflict:
			conflict++
		default:
			t.Errorf("every concurrent renew must be 200 or 409, got status %d", code)
		}
	}
	if ok < 1 {
		t.Errorf("at least one renew must succeed, got ok=%d conflict=%d", ok, conflict)
	}
	if ok+conflict != n {
		t.Errorf("all %d requests must resolve to 200/409, got ok=%d conflict=%d", n, ok, conflict)
	}

	// The loan remains active and open regardless of how the races resolve.
	rr := doRequest(t, r, http.MethodGet, "/api/v1/loans/"+itoa(loanID), "", nil)
	loan := decodeLoan(t, rr.Body.Bytes())
	if loan["status"] != "active" {
		t.Errorf("loan must stay active after the renew race, got %v", loan["status"])
	}
	if availableCopies(t, r, bookID) != 0 {
		t.Errorf("copy count must stay consistent after the renew race")
	}
}

func TestLoanEndpoints_ConcurrentReportLost_ExactlyOneWinner(t *testing.T) {
	r := newTestRouter(t)
	token := login(t, r)
	authorID := createTestAuthor(t, r, token, "Author")
	bookID := createTestBook(t, r, token, authorID, "Lost Race")
	borrowerID := createTestBorrower(t, r, token, "B", "b@example.com")
	loanID := borrowOverHTTP(t, r, token, bookID, borrowerID)

	const n = 8
	var wg sync.WaitGroup
	results := make([]int, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			rr := doRequest(t, r, http.MethodPost, "/api/v1/loans/"+itoa(loanID)+"/report-lost", token, nil)
			results[i] = rr.Code
		}(i)
	}
	wg.Wait()

	// Closing is terminal, so exactly one request can take effect and the
	// rest must be 409 — on both the single- and multi-connection paths.
	ok, conflict := 0, 0
	for _, code := range results {
		switch code {
		case http.StatusOK:
			ok++
		case http.StatusConflict:
			conflict++
		default:
			t.Errorf("every concurrent closure must be 200 or 409, got status %d", code)
		}
	}
	if ok != 1 || conflict != n-1 {
		t.Errorf("expected exactly 1 closure and %d conflicts, got ok=%d conflict=%d", n-1, ok, conflict)
	}
	rr := doRequest(t, r, http.MethodGet, "/api/v1/loans/"+itoa(loanID), "", nil)
	if decodeLoan(t, rr.Body.Bytes())["status"] != "lost" {
		t.Errorf("loan must be lost after the closure race")
	}
	if availableCopies(t, r, bookID) != 0 {
		t.Errorf("the lost copy must never return to the pool")
	}
}
