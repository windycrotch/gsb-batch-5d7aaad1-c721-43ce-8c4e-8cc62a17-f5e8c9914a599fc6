package main

// Relation scenario tests for the idempotent follow/unfollow rework.
//
// These tests exercise the real RelationServiceImpl against a real Postgres
// database (the same database the service uses in production) together with a
// controllable in-process UserClient stub. They cover:
//
//   - repeated / concurrent follow of the same pair -> exactly one relation row;
//   - repeated unfollow and unfollow of a never-followed user -> success, no side effect;
//   - concurrent follow + unfollow storms and a controlled interleaving where
//     the last successful write determines the final state;
//   - follow / follower / friend lists de-duplicated by user id, with failed
//     user-service lookups omitted instead of producing nil slots;
//   - the built-in ChatGPT user present exactly once in the friend list, even
//     when every real friend lookup fails;
//   - the legacy-data de-duplication + unique-index migration helper.
//
// By default the tests look for a local Postgres on a few common DSNs. To run
// them against a dedicated database, start Postgres and set RELATION_TEST_DSN,
// for example:
//
//	docker run -d --name toktik-rel-pg -e POSTGRES_PASSWORD=postgres \
//	  -e POSTGRES_DB=toktik_relation -p 55435:5432 postgres:16-alpine
//	RELATION_TEST_DSN="host=127.0.0.1 user=postgres password=postgres \
//	  dbname=toktik_relation port=55435 sslmode=disable" \
//	  go test -gcflags=-l -count=1 -v ./service/relation/
//
// If no database is reachable the scenario tests skip (the sqlmock-based unit
// tests in handler_test.go still run and keep the package green).

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"toktik/constant/biz"
	"toktik/kitex_gen/douyin/relation"
	"toktik/kitex_gen/douyin/user"
	"toktik/repo"
	"toktik/repo/model"

	"github.com/cloudwego/kitex/client/callopt"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// ---------------------------------------------------------------------------
// Controllable user-service stub
// ---------------------------------------------------------------------------

// scenarioUserClient is a programmable userservice.Client replacement: it can
// return controlled users, RPC errors, non-OK status codes, and block a
// specific user lookup on a gate to create deterministic interleavings.
type scenarioUserClient struct {
	mu         sync.Mutex
	users      map[uint32]*user.User
	failRPC    map[uint32]bool
	failStatus map[uint32]bool
	gated      map[uint32]bool
	calls      []uint32

	// enterHook, when set, is invoked once per GetUser call before any gate.
	enterHook func(id uint32)
	// gate, when non-nil and the requested id is gated, blocks GetUser until
	// the channel is closed or the context is canceled.
	gate <-chan struct{}
}

func newScenarioUserClient() *scenarioUserClient {
	return &scenarioUserClient{
		users:      make(map[uint32]*user.User),
		failRPC:    make(map[uint32]bool),
		failStatus: make(map[uint32]bool),
		gated:      make(map[uint32]bool),
	}
}

func (c *scenarioUserClient) addUser(id uint32, name string) *user.User {
	u := &user.User{Id: id, Name: name}
	c.mu.Lock()
	c.users[id] = u
	c.mu.Unlock()
	return u
}

func (c *scenarioUserClient) setFailRPC(id uint32) {
	c.mu.Lock()
	c.failRPC[id] = true
	c.mu.Unlock()
}

func (c *scenarioUserClient) setFailStatus(id uint32) {
	c.mu.Lock()
	c.failStatus[id] = true
	c.mu.Unlock()
}

func (c *scenarioUserClient) setGated(id uint32, gate <-chan struct{}) {
	c.mu.Lock()
	c.gated[id] = true
	c.gate = gate
	c.mu.Unlock()
}

func (c *scenarioUserClient) callCount(id uint32) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, got := range c.calls {
		if got == id {
			n++
		}
	}
	return n
}

func (c *scenarioUserClient) GetUser(ctx context.Context, req *user.UserRequest, _ ...callopt.Option) (*user.UserResponse, error) {
	id := req.UserId

	c.mu.Lock()
	c.calls = append(c.calls, id)
	_, isGated := c.gated[id]
	gate := c.gate
	rpcFail := c.failRPC[id]
	statusFail := c.failStatus[id]
	u, known := c.users[id]
	hook := c.enterHook
	c.mu.Unlock()

	if hook != nil {
		hook(id)
	}
	if isGated && gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	if rpcFail {
		return nil, errors.New("controlled user-service RPC outage")
	}
	if statusFail {
		return &user.UserResponse{StatusCode: biz.UnableToQueryUser, User: nil}, nil
	}
	if !known || u == nil {
		return &user.UserResponse{StatusCode: biz.UserNotFound, User: nil}, nil
	}
	return &user.UserResponse{StatusCode: biz.OkStatusCode, User: u}, nil
}

// ---------------------------------------------------------------------------
// Real Postgres harness
// ---------------------------------------------------------------------------

// scenarioTestDBName is a dedicated database created on a discovered local
// Postgres server so the scenario tests never truncate or migrate an
// application database that happens to be reachable on the same server.
const scenarioTestDBName = "toktik_relation_ut"

type pgServer struct {
	host     string
	port     string
	user     string
	password string
}

func relationScenarioDSN() string {
	// Explicit DSN wins; the caller owns that database.
	for _, envName := range []string{"RELATION_TEST_DSN", "TEST_DATABASE_DSN", "DATABASE_DSN", "PG_DSN"} {
		if dsn := os.Getenv(envName); dsn != "" {
			return dsn
		}
	}

	// Otherwise discover a local Postgres and use an isolated test database.
	var servers []pgServer
	if host := os.Getenv("PGSQL_HOST"); host != "" {
		port := os.Getenv("PGSQL_PORT")
		if port == "" {
			port = "5432"
		}
		user := os.Getenv("PGSQL_USER")
		if user == "" {
			user = "postgres"
		}
		servers = append(servers, pgServer{host: host, port: port, user: user, password: os.Getenv("PGSQL_PASSWORD")})
	}
	servers = append(servers,
		pgServer{host: "127.0.0.1", port: "55435", user: "postgres", password: "postgres"},
		pgServer{host: "127.0.0.1", port: "5432", user: "postgres", password: "postgres"},
		pgServer{host: "127.0.0.1", port: "5432", user: "postgres", password: "example"},
		pgServer{host: "localhost", port: "5432", user: "postgres", password: ""},
	)
	for _, srv := range servers {
		if dsn, ok := ensureScenarioDatabase(srv); ok {
			return dsn
		}
	}
	return ""
}

func fmtDSN(host, port, user, password, dbname string) string {
	return "host=" + host + " port=" + port + " user=" + user +
		" password=" + password + " dbname=" + dbname + " sslmode=disable"
}

// ensureScenarioDatabase pings the server's maintenance "postgres" database and
// creates the dedicated scenario database if missing. It returns a DSN pointing
// at that isolated database.
func ensureScenarioDatabase(srv pgServer) (string, bool) {
	adminDSN := fmtDSN(srv.host, srv.port, srv.user, srv.password, "postgres")
	db, err := gorm.Open(postgres.Open(adminDSN), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return "", false
	}
	sqlDB, err := db.DB()
	if err != nil {
		return "", false
	}
	defer sqlDB.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := sqlDB.PingContext(ctx); err != nil {
		return "", false
	}

	var exists int64
	if err := db.Raw(`SELECT count(*) FROM pg_database WHERE datname = $1`, scenarioTestDBName).Scan(&exists).Error; err != nil {
		return "", false
	}
	if exists == 0 {
		// Name is a compile-time constant, so no injection surface.
		if err := db.Exec(`CREATE DATABASE ` + scenarioTestDBName).Error; err != nil {
			return "", false
		}
	}
	return fmtDSN(srv.host, srv.port, srv.user, srv.password, scenarioTestDBName), true
}

// setupRelationScenario connects to a real Postgres, ensures the deduplicated
// unique-index schema, wipes the relations table, and points the service's
// global repo query handle at it. The global UserClient is restored on cleanup.
func setupRelationScenario(t *testing.T) *gorm.DB {
	t.Helper()

	dsn := relationScenarioDSN()
	if dsn == "" {
		t.Skip("no local Postgres reachable; set RELATION_TEST_DSN to run relation scenario tests")
	}

	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open relation test db: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sql db: %v", err)
	}
	if err := sqlDB.Ping(); err != nil {
		t.Fatalf("ping relation test db: %v", err)
	}
	if err := repo.EnsureRelationSchema(db); err != nil {
		t.Fatalf("ensure relation schema: %v", err)
	}
	if err := db.Exec("TRUNCATE TABLE relations RESTART IDENTITY").Error; err != nil {
		t.Fatalf("truncate relations: %v", err)
	}
	repo.SetDefault(db)

	previousUserClient := UserClient
	t.Cleanup(func() {
		UserClient = previousUserClient
		_ = db.Exec("TRUNCATE TABLE relations").Error
		_ = sqlDB.Close()
	})
	return db
}

// ---------------------------------------------------------------------------
// DB assertion helpers
// ---------------------------------------------------------------------------

func countRelationRows(t *testing.T, db *gorm.DB, actorID, targetID uint32, unscoped bool) int64 {
	t.Helper()
	q := db.Model(&model.Relation{})
	if unscoped {
		q = q.Unscoped()
	}
	var n int64
	if err := q.Where("user_id = ? AND target_id = ?", actorID, targetID).Count(&n).Error; err != nil {
		t.Fatalf("count relations %d->%d: %v", actorID, targetID, err)
	}
	return n
}

func countAllRelationRows(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	if err := db.Unscoped().Model(&model.Relation{}).Count(&n).Error; err != nil {
		t.Fatalf("count all relations: %v", err)
	}
	return n
}

func countDuplicatePairGroups(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	row := db.Raw(`SELECT count(*) FROM (
		SELECT user_id, target_id FROM relations
		GROUP BY user_id, target_id HAVING count(*) > 1
	) AS dup_groups`)
	if err := row.Scan(&n).Error; err != nil {
		t.Fatalf("count duplicate groups: %v", err)
	}
	return n
}

func seedRelationRow(t *testing.T, db *gorm.DB, actorID, targetID uint32, softDeleted bool) {
	t.Helper()
	var sql string
	if softDeleted {
		sql = `INSERT INTO relations (created_at, updated_at, deleted_at, user_id, target_id)
			VALUES (NOW(), NOW(), NOW(), $1, $2)`
	} else {
		sql = `INSERT INTO relations (created_at, updated_at, deleted_at, user_id, target_id)
			VALUES (NOW(), NOW(), NULL, $1, $2)`
	}
	if err := db.Exec(sql, actorID, targetID).Error; err != nil {
		t.Fatalf("seed relation %d->%d: %v", actorID, targetID, err)
	}
}

func dropRelationUniqueIndex(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.Exec(`DROP INDEX IF EXISTS ` + repo.RelationUniqueIndex).Error; err != nil {
		t.Fatalf("drop unique index: %v", err)
	}
}

func relationIDs(users []*user.User) []uint32 {
	ids := make([]uint32, 0, len(users))
	for _, u := range users {
		ids = append(ids, u.GetId())
	}
	return ids
}

func assertNoNilUsers(t *testing.T, users []*user.User) {
	t.Helper()
	for i, u := range users {
		if u == nil {
			t.Fatalf("user list contains nil slot at index %d", i)
		}
	}
}

func assertIDSet(t *testing.T, got []uint32, want ...uint32) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("id set mismatch: got %v (len %d), want %v (len %d)", got, len(got), want, len(want))
	}
	wantSet := make(map[uint32]struct{}, len(want))
	for _, id := range want {
		wantSet[id] = struct{}{}
	}
	gotSet := make(map[uint32]int, len(got))
	for _, id := range got {
		gotSet[id]++
		if _, ok := wantSet[id]; !ok {
			t.Fatalf("unexpected user id %d in list %v", id, got)
		}
	}
	for id := range wantSet {
		if gotSet[id] != 1 {
			t.Fatalf("user id %d expected exactly once, got %d in %v", id, gotSet[id], got)
		}
	}
}

// ---------------------------------------------------------------------------
// Handler call helpers
// ---------------------------------------------------------------------------

func scenarioFollow(t *testing.T, svc *RelationServiceImpl, actorID, targetID uint32) *relation.RelationActionResponse {
	t.Helper()
	resp, err := svc.Follow(context.Background(), &relation.RelationActionRequest{
		ActorId: actorID,
		UserId:  targetID,
	})
	if err != nil {
		t.Fatalf("Follow(%d->%d) returned Go error: %v", actorID, targetID, err)
	}
	if resp == nil {
		t.Fatalf("Follow(%d->%d) returned nil response", actorID, targetID)
	}
	return resp
}

func scenarioUnfollow(t *testing.T, svc *RelationServiceImpl, actorID, targetID uint32) *relation.RelationActionResponse {
	t.Helper()
	resp, err := svc.Unfollow(context.Background(), &relation.RelationActionRequest{
		ActorId: actorID,
		UserId:  targetID,
	})
	if err != nil {
		t.Fatalf("Unfollow(%d->%d) returned Go error: %v", actorID, targetID, err)
	}
	if resp == nil {
		t.Fatalf("Unfollow(%d->%d) returned nil response", actorID, targetID)
	}
	return resp
}

func scenarioFollowList(t *testing.T, svc *RelationServiceImpl, actorID, userID uint32) *relation.FollowListResponse {
	t.Helper()
	resp, err := svc.GetFollowList(context.Background(), &relation.FollowListRequest{
		ActorId: actorID,
		UserId:  userID,
	})
	if err != nil {
		t.Fatalf("GetFollowList(%d) returned Go error: %v", userID, err)
	}
	if resp == nil {
		t.Fatalf("GetFollowList(%d) returned nil response", userID)
	}
	return resp
}

func scenarioFollowerList(t *testing.T, svc *RelationServiceImpl, actorID, userID uint32) *relation.FollowerListResponse {
	t.Helper()
	resp, err := svc.GetFollowerList(context.Background(), &relation.FollowerListRequest{
		ActorId: actorID,
		UserId:  userID,
	})
	if err != nil {
		t.Fatalf("GetFollowerList(%d) returned Go error: %v", userID, err)
	}
	if resp == nil {
		t.Fatalf("GetFollowerList(%d) returned nil response", userID)
	}
	return resp
}

func scenarioFriendList(t *testing.T, svc *RelationServiceImpl, actorID, userID uint32) *relation.FriendListResponse {
	t.Helper()
	resp, err := svc.GetFriendList(context.Background(), &relation.FriendListRequest{
		ActorId: actorID,
		UserId:  userID,
	})
	if err != nil {
		t.Fatalf("GetFriendList(%d) returned Go error: %v", userID, err)
	}
	if resp == nil {
		t.Fatalf("GetFriendList(%d) returned nil response", userID)
	}
	return resp
}

// ---------------------------------------------------------------------------
// Scenario tests
// ---------------------------------------------------------------------------

// TestRelationScenario_DuplicateFollowIdempotent covers repeated sequential
// and concurrent follows of the same pair: every call succeeds and exactly
// one physical relation row remains, and the follow list shows the user once.
// It also verifies revival of a soft-deleted row.
func TestRelationScenario_DuplicateFollowIdempotent(t *testing.T) {
	db := setupRelationScenario(t)
	stub := newScenarioUserClient()
	UserClient = stub

	const actorID, targetID uint32 = 1001, 2001
	stub.addUser(targetID, "target-2001")
	svc := &RelationServiceImpl{}
	ctx := context.Background()

	// Five sequential repeated follows must all succeed and collapse to one row.
	for i := 0; i < 5; i++ {
		resp := scenarioFollow(t, svc, actorID, targetID)
		if resp.StatusCode != biz.OkStatusCode {
			t.Fatalf("sequential follow #%d status_code=%d msg=%q, want %d",
				i, resp.StatusCode, resp.StatusMsg, biz.OkStatusCode)
		}
	}
	if n := countRelationRows(t, db, actorID, targetID, true); n != 1 {
		t.Fatalf("after 5 sequential follows: want 1 physical row, got %d", n)
	}

	// Thirty-two concurrent repeated follows must all succeed and still leave
	// exactly one row (the unique index + upsert serialize the writers).
	const concurrent = 32
	var wg sync.WaitGroup
	var mu sync.Mutex
	statuses := make([]uint32, 0, concurrent)
	var goErrs []error
	for i := 0; i < concurrent; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := svc.Follow(ctx, &relation.RelationActionRequest{ActorId: actorID, UserId: targetID})
			if err != nil {
				mu.Lock()
				goErrs = append(goErrs, err)
				mu.Unlock()
				return
			}
			mu.Lock()
			statuses = append(statuses, resp.StatusCode)
			mu.Unlock()
		}()
	}
	wg.Wait()
	for _, err := range goErrs {
		t.Errorf("concurrent Follow returned Go error: %v", err)
	}
	for i, sc := range statuses {
		if sc != biz.OkStatusCode {
			t.Errorf("concurrent follow #%d status_code=%d, want ok", i, sc)
		}
	}
	if len(statuses) != concurrent {
		t.Fatalf("expected %d follow responses, got %d", concurrent, len(statuses))
	}
	if n := countRelationRows(t, db, actorID, targetID, true); n != 1 {
		t.Fatalf("after concurrent follows: want 1 physical row, got %d", n)
	}
	if groups := countDuplicatePairGroups(t, db); groups != 0 {
		t.Fatalf("found %d duplicate (user_id,target_id) groups", groups)
	}

	// The follow list de-duplicates and returns the target exactly once.
	listResp := scenarioFollowList(t, svc, actorID, actorID)
	if listResp.StatusCode != biz.OkStatusCode {
		t.Fatalf("follow list status_code=%d msg=%q", listResp.StatusCode, listResp.StatusMsg)
	}
	assertNoNilUsers(t, listResp.UserList)
	assertIDSet(t, relationIDs(listResp.UserList), targetID)

	// A legacy soft-deleted row for the pair must be revived by a follow
	// instead of being blocked by the unique index or left inactive.
	if err := db.Exec(`UPDATE relations SET deleted_at = NOW()
		WHERE user_id = $1 AND target_id = $2`, actorID, targetID).Error; err != nil {
		t.Fatalf("soft-delete relation: %v", err)
	}
	resp := scenarioFollow(t, svc, actorID, targetID)
	if resp.StatusCode != biz.OkStatusCode {
		t.Fatalf("re-follow after soft-delete status_code=%d msg=%q", resp.StatusCode, resp.StatusMsg)
	}
	if n := countRelationRows(t, db, actorID, targetID, true); n != 1 {
		t.Fatalf("after revival: want 1 physical row, got %d", n)
	}
	var activeCount int64
	if err := db.Model(&model.Relation{}).
		Where("user_id = ? AND target_id = ?", actorID, targetID).
		Count(&activeCount).Error; err != nil {
		t.Fatalf("count active rows: %v", err)
	}
	if activeCount != 1 {
		t.Fatalf("after revival: want 1 active row, got %d", activeCount)
	}
	listResp = scenarioFollowList(t, svc, actorID, actorID)
	assertIDSet(t, relationIDs(listResp.UserList), targetID)
}

// TestRelationScenario_DuplicateUnfollowSuccessNoSideEffect covers unfollowing
// a user that is not followed (must be success with no row changes) and
// repeated unfollows after a normal follow/unfollow cycle.
func TestRelationScenario_DuplicateUnfollowSuccessNoSideEffect(t *testing.T) {
	db := setupRelationScenario(t)
	stub := newScenarioUserClient()
	UserClient = stub

	const actorID, followedID, neverFollowedID uint32 = 1002, 2002, 2003
	stub.addUser(followedID, "followed-2002")
	svc := &RelationServiceImpl{}

	// Unfollow a pair that has never had a relation: success, zero side effects.
	resp := scenarioUnfollow(t, svc, actorID, neverFollowedID)
	if resp.StatusCode != biz.OkStatusCode {
		t.Fatalf("unfollow never-followed user status_code=%d msg=%q, want success",
			resp.StatusCode, resp.StatusMsg)
	}
	if n := countRelationRows(t, db, actorID, neverFollowedID, true); n != 0 {
		t.Fatalf("unfollow of absent relation created/left %d rows", n)
	}
	if total := countAllRelationRows(t, db); total != 0 {
		t.Fatalf("unfollow of absent relation left %d total rows", total)
	}

	// Follow, unfollow, then unfollow again: both unfollows succeed and the
	// pair ends with no rows.
	if r := scenarioFollow(t, svc, actorID, followedID); r.StatusCode != biz.OkStatusCode {
		t.Fatalf("follow setup status=%d", r.StatusCode)
	}
	if n := countRelationRows(t, db, actorID, followedID, true); n != 1 {
		t.Fatalf("setup: want 1 row, got %d", n)
	}
	if r := scenarioUnfollow(t, svc, actorID, followedID); r.StatusCode != biz.OkStatusCode {
		t.Fatalf("first unfollow status_code=%d msg=%q", r.StatusCode, r.StatusMsg)
	}
	if n := countRelationRows(t, db, actorID, followedID, true); n != 0 {
		t.Fatalf("after unfollow: want 0 physical rows (hard delete), got %d", n)
	}
	if r := scenarioUnfollow(t, svc, actorID, followedID); r.StatusCode != biz.OkStatusCode {
		t.Fatalf("duplicate unfollow status_code=%d msg=%q, want success", r.StatusCode, r.StatusMsg)
	}
	if n := countRelationRows(t, db, actorID, followedID, true); n != 0 {
		t.Fatalf("after duplicate unfollow: want 0 rows, got %d", n)
	}

	// The follow list is still a successful (empty) list, never an error.
	listResp := scenarioFollowList(t, svc, actorID, actorID)
	if listResp.StatusCode != biz.OkStatusCode {
		t.Fatalf("empty follow list status_code=%d", listResp.StatusCode)
	}
	if len(listResp.UserList) != 0 {
		t.Fatalf("empty follow list should have 0 users, got %v", relationIDs(listResp.UserList))
	}
}

// TestRelationScenario_ConcurrentFollowUnfollowNoDuplicates storms the same
// pair with many concurrent follow and unfollow calls. The service must never
// return Go errors or non-OK statuses for the healthy stub, must never leave
// duplicate rows, and must end in a coherent state.
func TestRelationScenario_ConcurrentFollowUnfollowNoDuplicates(t *testing.T) {
	db := setupRelationScenario(t)
	stub := newScenarioUserClient()
	UserClient = stub

	const actorID, targetID uint32 = 1004, 2004
	stub.addUser(targetID, "race-target")
	svc := &RelationServiceImpl{}
	ctx := context.Background()

	const workersPerOp = 40
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var statuses []uint32
	var goErrs []error
	record := func(resp *relation.RelationActionResponse, err error) {
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			goErrs = append(goErrs, err)
			return
		}
		statuses = append(statuses, resp.StatusCode)
	}
	for i := 0; i < workersPerOp; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			resp, err := svc.Follow(ctx, &relation.RelationActionRequest{ActorId: actorID, UserId: targetID})
			record(resp, err)
		}()
		go func() {
			defer wg.Done()
			<-start
			resp, err := svc.Unfollow(ctx, &relation.RelationActionRequest{ActorId: actorID, UserId: targetID})
			record(resp, err)
		}()
	}
	close(start)
	wg.Wait()

	for _, err := range goErrs {
		t.Errorf("concurrent relation op returned Go error: %v", err)
	}
	for i, sc := range statuses {
		if sc != biz.OkStatusCode {
			t.Errorf("concurrent op #%d returned status_code=%d, want success", i, sc)
		}
	}
	if len(statuses) != 2*workersPerOp {
		t.Fatalf("expected %d responses, got %d", 2*workersPerOp, len(statuses))
	}

	// Invariant regardless of interleaving: at most one row for the pair and
	// no duplicate pair groups in the whole table.
	if n := countRelationRows(t, db, actorID, targetID, true); n > 1 {
		t.Fatalf("concurrent storm left %d rows for the pair, want <= 1", n)
	}
	if groups := countDuplicatePairGroups(t, db); groups != 0 {
		t.Fatalf("concurrent storm left %d duplicate pair groups", groups)
	}

	// Settle to a known state with sequential operations and verify lists.
	if r := scenarioFollow(t, svc, actorID, targetID); r.StatusCode != biz.OkStatusCode {
		t.Fatalf("settle follow failed: %d", r.StatusCode)
	}
	if n := countRelationRows(t, db, actorID, targetID, true); n != 1 {
		t.Fatalf("settle follow: want 1 row, got %d", n)
	}
	if listResp := scenarioFollowList(t, svc, actorID, actorID); len(listResp.UserList) != 1 {
		t.Fatalf("settle follow list: want 1 user, got %v", relationIDs(listResp.UserList))
	}
	if r := scenarioUnfollow(t, svc, actorID, targetID); r.StatusCode != biz.OkStatusCode {
		t.Fatalf("settle unfollow failed: %d", r.StatusCode)
	}
	if n := countRelationRows(t, db, actorID, targetID, true); n != 0 {
		t.Fatalf("settle unfollow: want 0 rows, got %d", n)
	}
	if r := scenarioUnfollow(t, svc, actorID, targetID); r.StatusCode != biz.OkStatusCode {
		t.Fatalf("settle duplicate unfollow failed: %d", r.StatusCode)
	}
}

// TestRelationScenario_ControlledInterleaveLastWriteWins deterministically
// interleaves a Follow (paused inside the user-service call, before its DB
// write) with an Unfollow, then releases the Follow. The Follow's upsert is
// the last successful write, so the final state must be followed with exactly
// one row.
func TestRelationScenario_ControlledInterleaveLastWriteWins(t *testing.T) {
	db := setupRelationScenario(t)
	stub := newScenarioUserClient()
	UserClient = stub

	const actorID, targetID uint32 = 1005, 2005
	stub.addUser(targetID, "last-wins")
	svc := &RelationServiceImpl{}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	stub.setGated(targetID, gate)
	stub.enterHook = func(uint32) {
		select {
		case entered <- struct{}{}:
		default:
		}
	}

	// Launch a Follow that blocks in the user-service stub before writing.
	followDone := make(chan *relation.RelationActionResponse, 1)
	var followErr error
	go func() {
		resp, err := svc.Follow(ctx, &relation.RelationActionRequest{ActorId: actorID, UserId: targetID})
		followErr = err
		followDone <- resp
	}()

	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for blocked Follow to reach user service")
	}

	// While the Follow is paused before its write, Unfollow the pair (absent).
	unfollowResp := scenarioUnfollow(t, svc, actorID, targetID)
	if unfollowResp.StatusCode != biz.OkStatusCode {
		t.Fatalf("interleaved unfollow status=%d", unfollowResp.StatusCode)
	}
	if n := countRelationRows(t, db, actorID, targetID, true); n != 0 {
		t.Fatalf("unfollow while follow paused: want 0 rows, got %d", n)
	}

	// Release the Follow; its upsert lands last.
	close(gate)
	var followResp *relation.RelationActionResponse
	select {
	case followResp = <-followDone:
	case <-time.After(10 * time.Second):
		t.Fatal("blocked Follow did not complete after gate release")
	}
	if followErr != nil {
		t.Fatalf("released Follow returned Go error: %v", followErr)
	}
	if followResp == nil || followResp.StatusCode != biz.OkStatusCode {
		t.Fatalf("released Follow resp=%v, want success", followResp)
	}

	// Last successful write is the Follow -> exactly one active relation.
	if n := countRelationRows(t, db, actorID, targetID, true); n != 1 {
		t.Fatalf("final state after last-write interleaving: want 1 row, got %d", n)
	}
	isFollowResp, err := svc.IsFollow(context.Background(), &relation.IsFollowRequest{
		ActorId: actorID,
		UserId:  targetID,
	})
	if err != nil {
		t.Fatalf("IsFollow returned error: %v", err)
	}
	if !isFollowResp.Result {
		t.Fatal("IsFollow=false after Follow was the last write, want true")
	}
	listResp := scenarioFollowList(t, svc, actorID, actorID)
	assertNoNilUsers(t, listResp.UserList)
	assertIDSet(t, relationIDs(listResp.UserList), targetID)
}

// TestRelationScenario_FollowListPartialUserFailure seeds duplicate legacy
// relation rows plus users whose service calls fail (RPC error and non-OK
// status). The follow list must still succeed, de-duplicate the surviving
// users, omit failed ones, and never expose a nil slot.
func TestRelationScenario_FollowListPartialUserFailure(t *testing.T) {
	db := setupRelationScenario(t)
	stub := newScenarioUserClient()
	UserClient = stub

	const actorID uint32 = 3001
	const (
		ok1     uint32 = 3101
		rpcFail uint32 = 3102
		statusF uint32 = 3103
		ok2     uint32 = 3104
		deleted uint32 = 3105
	)
	stub.addUser(ok1, "ok-3101")
	stub.addUser(ok2, "ok-3104")
	stub.setFailRPC(rpcFail)
	stub.setFailStatus(statusF)
	stub.addUser(deleted, "soft-deleted-target")

	// Remove the unique index to simulate a legacy table full of duplicates.
	dropRelationUniqueIndex(t, db)
	seedRelationRow(t, db, actorID, ok1, false)
	seedRelationRow(t, db, actorID, ok1, false) // duplicate legacy row
	seedRelationRow(t, db, actorID, rpcFail, false)
	seedRelationRow(t, db, actorID, statusF, false)
	seedRelationRow(t, db, actorID, ok2, false)
	seedRelationRow(t, db, actorID, deleted, true) // soft-deleted, must be ignored

	svc := &RelationServiceImpl{}
	resp := scenarioFollowList(t, svc, actorID, actorID)
	if resp.StatusCode != biz.OkStatusCode {
		t.Fatalf("follow list with partial user failures status_code=%d msg=%q",
			resp.StatusCode, resp.StatusMsg)
	}
	assertNoNilUsers(t, resp.UserList)
	ids := relationIDs(resp.UserList)
	assertIDSet(t, ids, ok1, ok2)
	if stub.callCount(rpcFail) == 0 || stub.callCount(statusF) == 0 {
		t.Fatalf("expected failed users to be queried, calls rpcFail=%d statusFail=%d",
			stub.callCount(rpcFail), stub.callCount(statusF))
	}
}

// TestRelationScenario_FollowerListPartialUserFailure mirrors the follow-list
// case for the follower list.
func TestRelationScenario_FollowerListPartialUserFailure(t *testing.T) {
	db := setupRelationScenario(t)
	stub := newScenarioUserClient()
	UserClient = stub

	const userID uint32 = 3002 // the user whose followers are listed
	const (
		ok1     uint32 = 3201
		rpcFail uint32 = 3202
		ok2     uint32 = 3203
	)
	stub.addUser(ok1, "follower-3201")
	stub.addUser(ok2, "follower-3203")
	stub.setFailRPC(rpcFail)

	dropRelationUniqueIndex(t, db)
	seedRelationRow(t, db, ok1, userID, false)
	seedRelationRow(t, db, ok1, userID, false) // duplicate legacy follower row
	seedRelationRow(t, db, rpcFail, userID, false)
	seedRelationRow(t, db, ok2, userID, false)

	svc := &RelationServiceImpl{}
	resp := scenarioFollowerList(t, svc, userID, userID)
	if resp.StatusCode != biz.OkStatusCode {
		t.Fatalf("follower list with partial user failures status_code=%d msg=%q",
			resp.StatusCode, resp.StatusMsg)
	}
	assertNoNilUsers(t, resp.UserList)
	assertIDSet(t, relationIDs(resp.UserList), ok1, ok2)
}

// TestRelationScenario_FriendListChatGPTAndPartialFailure verifies the friend
// list (mutual follows) de-duplicates, omits users whose lookup failed, keeps
// one-way relations out, and always contains the built-in ChatGPT user exactly
// once.
func TestRelationScenario_FriendListChatGPTAndPartialFailure(t *testing.T) {
	db := setupRelationScenario(t)
	stub := newScenarioUserClient()
	UserClient = stub

	const owner uint32 = 3003
	const (
		friendOK        uint32 = 3301 // mutual, user service OK
		friendFail      uint32 = 3302 // mutual, user service RPC failure
		friendDup       uint32 = 3303 // mutual, OK, with a duplicate legacy row
		oneWayFollowing uint32 = 3304 // owner follows but not followed back
		oneWayFollower  uint32 = 3305 // follows owner but owner does not follow
	)
	stub.addUser(friendOK, "friend-3301")
	stub.setFailRPC(friendFail)
	stub.addUser(friendDup, "friend-3303")
	stub.addUser(oneWayFollowing, "one-way-following")
	stub.addUser(oneWayFollower, "one-way-follower")

	dropRelationUniqueIndex(t, db)
	// Mutual friends (both directions).
	seedRelationRow(t, db, owner, friendOK, false)
	seedRelationRow(t, db, friendOK, owner, false)
	seedRelationRow(t, db, owner, friendFail, false)
	seedRelationRow(t, db, friendFail, owner, false)
	seedRelationRow(t, db, owner, friendDup, false)
	seedRelationRow(t, db, friendDup, owner, false)
	seedRelationRow(t, db, owner, friendDup, false) // duplicate legacy follow row
	// One-way relations must not appear as friends.
	seedRelationRow(t, db, owner, oneWayFollowing, false)
	seedRelationRow(t, db, oneWayFollower, owner, false)

	svc := &RelationServiceImpl{}
	resp := scenarioFriendList(t, svc, owner, owner)
	if resp.StatusCode != biz.OkStatusCode {
		t.Fatalf("friend list with partial failures status_code=%d msg=%q",
			resp.StatusCode, resp.StatusMsg)
	}
	assertNoNilUsers(t, resp.UserList)

	ids := relationIDs(resp.UserList)
	assertIDSet(t, ids, biz.ChatGPTUser.Id, friendOK, friendDup)

	chatGPTCount := 0
	for _, u := range resp.UserList {
		if u.Id == biz.ChatGPTUser.Id {
			chatGPTCount++
			if u.Name != biz.ChatGPTUser.Name {
				t.Fatalf("ChatGPT entry name = %q, want %q", u.Name, biz.ChatGPTUser.Name)
			}
		}
	}
	if chatGPTCount != 1 {
		t.Fatalf("ChatGPT user expected exactly 1 occurrence, got %d in %v", chatGPTCount, ids)
	}

	// Even when every mutual-friend user lookup fails, the list succeeds and
	// contains only the built-in ChatGPT user (no nil slots, no duplicates).
	const owner2 uint32 = 3004
	const doomedFriend uint32 = 3401
	stub.setFailStatus(doomedFriend)
	seedRelationRow(t, db, owner2, doomedFriend, false)
	seedRelationRow(t, db, doomedFriend, owner2, false)

	resp2 := scenarioFriendList(t, svc, owner2, owner2)
	if resp2.StatusCode != biz.OkStatusCode {
		t.Fatalf("friend list with all user lookups failing status=%d", resp2.StatusCode)
	}
	assertNoNilUsers(t, resp2.UserList)
	assertIDSet(t, relationIDs(resp2.UserList), biz.ChatGPTUser.Id)
	if len(resp2.UserList) != 1 || resp2.UserList[0] != biz.ChatGPTUser {
		t.Fatalf("expected sole ChatGPT built-in pointer, got %#v", resp2.UserList)
	}
}

// TestRelationScenario_FriendListChatGPTExactlyOnce checks the happy path for
// the built-in ChatGPT user: it is present exactly once alongside real mutual
// friends, and a user with no friends gets just ChatGPT.
func TestRelationScenario_FriendListChatGPTExactlyOnce(t *testing.T) {
	setupRelationScenario(t)
	stub := newScenarioUserClient()
	UserClient = stub

	const owner, friend uint32 = 3005, 3501
	stub.addUser(owner, "owner-3005")
	stub.addUser(friend, "mutual-3501")
	svc := &RelationServiceImpl{}

	// Create a mutual friendship through the service itself.
	if r := scenarioFollow(t, svc, owner, friend); r.StatusCode != biz.OkStatusCode {
		t.Fatalf("owner follow friend: %d", r.StatusCode)
	}
	if r := scenarioFollow(t, svc, friend, owner); r.StatusCode != biz.OkStatusCode {
		t.Fatalf("friend follow owner: %d", r.StatusCode)
	}

	for i := 0; i < 3; i++ {
		resp := scenarioFriendList(t, svc, owner, owner)
		if resp.StatusCode != biz.OkStatusCode {
			t.Fatalf("friend list #%d status=%d", i, resp.StatusCode)
		}
		assertNoNilUsers(t, resp.UserList)
		assertIDSet(t, relationIDs(resp.UserList), biz.ChatGPTUser.Id, friend)
	}

	// A brand-new user with no relations still gets the built-in ChatGPT.
	const lonely uint32 = 3006
	stub.addUser(lonely, "lonely-3006")
	resp := scenarioFriendList(t, svc, lonely, lonely)
	if resp.StatusCode != biz.OkStatusCode {
		t.Fatalf("lonely friend list status=%d", resp.StatusCode)
	}
	assertNoNilUsers(t, resp.UserList)
	assertIDSet(t, relationIDs(resp.UserList), biz.ChatGPTUser.Id)
	if len(resp.UserList) != 1 || resp.UserList[0].Id != biz.ChatGPTUser.Id {
		t.Fatalf("lonely user friend list = %v, want only ChatGPT", relationIDs(resp.UserList))
	}
}

// TestRelationScenario_EnsureRelationSchemaDedupsLegacyRows verifies the
// migration helper collapses dirty duplicate data (preferring active rows),
// creates the unique index, stays idempotent, and that the service's
// unfollow removes all leftover duplicate rows in one call.
func TestRelationScenario_EnsureRelationSchemaDedupsLegacyRows(t *testing.T) {
	db := setupRelationScenario(t)
	stub := newScenarioUserClient()
	UserClient = stub
	svc := &RelationServiceImpl{}

	// Simulate a legacy database that never had the unique index and accumulated
	// duplicate rows (including a mix of soft-deleted and active copies).
	dropRelationUniqueIndex(t, db)

	const pairActor, pairTarget uint32 = 4001, 4101
	seedRelationRow(t, db, pairActor, pairTarget, true)  // oldest, soft-deleted
	seedRelationRow(t, db, pairActor, pairTarget, false) // active
	seedRelationRow(t, db, pairActor, pairTarget, false) // active duplicate
	const dupActor, dupTarget uint32 = 4001, 4102
	seedRelationRow(t, db, dupActor, dupTarget, false)
	seedRelationRow(t, db, dupActor, dupTarget, false)

	if n := countAllRelationRows(t, db); n != 5 {
		t.Fatalf("seed: want 5 legacy rows, got %d", n)
	}

	// Run the dedup + index creation (same helper used by the migrate command).
	if err := repo.EnsureRelationSchema(db); err != nil {
		t.Fatalf("EnsureRelationSchema: %v", err)
	}
	if n := countRelationRows(t, db, pairActor, pairTarget, true); n != 1 {
		t.Fatalf("dedup pair 4001->4101: want 1 row, got %d", n)
	}
	var active int64
	if err := db.Model(&model.Relation{}).
		Where("user_id = ? AND target_id = ?", pairActor, pairTarget).Count(&active).Error; err != nil {
		t.Fatalf("count active kept row: %v", err)
	}
	if active != 1 {
		t.Fatalf("dedup must keep the active row for 4001->4101, active=%d", active)
	}
	if n := countRelationRows(t, db, dupActor, dupTarget, true); n != 1 {
		t.Fatalf("dedup pair 4001->4102: want 1 row, got %d", n)
	}
	if groups := countDuplicatePairGroups(t, db); groups != 0 {
		t.Fatalf("duplicate groups remain after migration: %d", groups)
	}

	// Index really exists in pg_indexes.
	var indexCount int64
	if err := db.Raw(`SELECT count(*) FROM pg_indexes
		WHERE tablename = 'relations' AND indexname = ?`, repo.RelationUniqueIndex).Scan(&indexCount).Error; err != nil {
		t.Fatalf("query pg_indexes: %v", err)
	}
	if indexCount != 1 {
		t.Fatalf("unique index %s not found (count=%d)", repo.RelationUniqueIndex, indexCount)
	}

	// Idempotent re-run.
	if err := repo.EnsureRelationSchema(db); err != nil {
		t.Fatalf("second EnsureRelationSchema: %v", err)
	}

	// The upsert path works against the migrated index and stays at one row.
	stub.addUser(pairTarget, "migrated-target")
	if r := scenarioFollow(t, svc, pairActor, pairTarget); r.StatusCode != biz.OkStatusCode {
		t.Fatalf("follow after migration status=%d", r.StatusCode)
	}
	if n := countRelationRows(t, db, pairActor, pairTarget, true); n != 1 {
		t.Fatalf("follow after migration: want 1 row, got %d", n)
	}

	// An unfollow must delete every physical row for a pair that still has
	// legacy duplicates (simulate by dropping the index and inserting copies).
	const bulkActor, bulkTarget uint32 = 4002, 4103
	dropRelationUniqueIndex(t, db)
	for i := 0; i < 3; i++ {
		seedRelationRow(t, db, bulkActor, bulkTarget, false)
	}
	if n := countRelationRows(t, db, bulkActor, bulkTarget, true); n != 3 {
		t.Fatalf("bulk seed: want 3 rows, got %d", n)
	}
	if r := scenarioUnfollow(t, svc, bulkActor, bulkTarget); r.StatusCode != biz.OkStatusCode {
		t.Fatalf("bulk legacy unfollow status=%d msg=%q", r.StatusCode, r.StatusMsg)
	}
	if n := countRelationRows(t, db, bulkActor, bulkTarget, true); n != 0 {
		t.Fatalf("unfollow must remove ALL duplicate rows, remaining=%d", n)
	}
	if r := scenarioUnfollow(t, svc, bulkActor, bulkTarget); r.StatusCode != biz.OkStatusCode {
		t.Fatalf("repeat unfollow after bulk delete status=%d", r.StatusCode)
	}

	// Restore the unique index for subsequent tests sharing this database.
	if err := repo.EnsureRelationSchema(db); err != nil {
		t.Fatalf("restore schema after bulk test: %v", err)
	}
}
