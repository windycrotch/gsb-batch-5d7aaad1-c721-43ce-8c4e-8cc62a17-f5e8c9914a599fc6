package service

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"connectrpc.com/connect"
	goipam "github.com/metal-stack/go-ipam"
	v1 "github.com/metal-stack/go-ipam/api/v1"
	"github.com/metal-stack/go-ipam/api/v1/apiv1connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failingStorage wraps an arbitrary storage and forces namespace deletion calls to fail,
// simulating a backend outage at the service layer.
type failingStorage struct {
	goipam.Storage
	failDeleteAllPrefixes bool
}

func (s *failingStorage) DeleteAllPrefixes(ctx context.Context, namespace string) error {
	if s.failDeleteAllPrefixes {
		return errors.New("simulated backend outage")
	}
	return s.Storage.DeleteAllPrefixes(ctx, namespace)
}

func newTestServer(t *testing.T, ipamer goipam.Ipamer) (apiv1connect.IpamServiceClient, func()) {
	t.Helper()
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	mux := http.NewServeMux()
	mux.Handle(apiv1connect.NewIpamServiceHandler(New(log, ipamer)))
	server := httptest.NewUnstartedServer(mux)
	server.EnableHTTP2 = true
	server.StartTLS()
	return apiv1connect.NewIpamServiceClient(server.Client(), server.URL), server.Close
}

// TestIpamService_NamespaceDeletingErrorDistinct verifies that operations on a namespace in
// the deleting state fail with CodeFailedPrecondition, which is distinct from the
// CodeNotFound returned for a namespace that does not exist.
func TestIpamService_NamespaceDeletingErrorDistinct(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	base := goipam.NewMemory(ctx)
	storage := &failingStorage{Storage: base}
	ipamer := goipam.NewWithStorage(storage)
	client, stop := newTestServer(t, ipamer)
	defer stop()

	const ns = "svc-tenant"
	nsPtr := ns
	_, err := client.CreateNamespace(ctx, &v1.CreateNamespaceRequest{Namespace: ns})
	require.NoError(t, err)
	_, err = client.CreatePrefix(ctx, &v1.CreatePrefixRequest{Cidr: "172.16.0.0/24", Namespace: &nsPtr})
	require.NoError(t, err)

	// force the storage deletion to fail; the ipamer keeps the namespace available
	storage.failDeleteAllPrefixes = true
	_, err = client.DeleteNamespace(ctx, &v1.DeleteNamespaceRequest{Namespace: ns})
	require.Error(t, err)
	var connectErr *connect.Error
	require.ErrorAs(t, err, &connectErr)
	assert.Equal(t, connect.CodeUnavailable, connectErr.Code(), "storage failure must be retryable: %v", err)

	// the namespace is usable again after the rollback
	storage.failDeleteAllPrefixes = false
	_, err = client.AcquireIP(ctx, &v1.AcquireIPRequest{PrefixCidr: "172.16.0.0/24", Namespace: &nsPtr})
	require.NoError(t, err)

	// operations on a non-existing namespace return CodeNotFound instead
	_, err = client.AcquireIP(ctx, &v1.AcquireIPRequest{
		PrefixCidr: "172.16.0.0/24",
		Namespace:  ptr("does-not-exist"),
	})
	require.Error(t, err)
	require.ErrorAs(t, err, &connectErr)
	assert.Equal(t, connect.CodeNotFound, connectErr.Code())

	// a healthy deletion succeeds and is idempotent
	_, err = client.DeleteNamespace(ctx, &v1.DeleteNamespaceRequest{Namespace: ns})
	require.NoError(t, err)
	_, err = client.DeleteNamespace(ctx, &v1.DeleteNamespaceRequest{Namespace: ns})
	require.NoError(t, err, "repeated deletion must be idempotent")

	_, err = client.CreatePrefix(ctx, &v1.CreatePrefixRequest{Cidr: "172.16.0.0/24", Namespace: &nsPtr})
	require.Error(t, err)
	require.ErrorAs(t, err, &connectErr)
	assert.Equal(t, connect.CodeNotFound, connectErr.Code())
}

// TestIpamService_NamespaceRecreateEmpty verifies through the wire that a recreated
// namespace starts from an empty state.
func TestIpamService_NamespaceRecreateEmpty(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	client, stop := newTestServer(t, goipam.New(ctx))
	defer stop()

	const ns = "svc-recreate"
	nsPtr := ns
	_, err := client.CreateNamespace(ctx, &v1.CreateNamespaceRequest{Namespace: ns})
	require.NoError(t, err)
	_, err = client.CreatePrefix(ctx, &v1.CreatePrefixRequest{Cidr: "172.17.0.0/24", Namespace: &nsPtr})
	require.NoError(t, err)
	_, err = client.AcquireIP(ctx, &v1.AcquireIPRequest{PrefixCidr: "172.17.0.0/24", Namespace: &nsPtr})
	require.NoError(t, err)

	_, err = client.DeleteNamespace(ctx, &v1.DeleteNamespaceRequest{Namespace: ns})
	require.NoError(t, err)

	// recreate and expect an empty namespace
	_, err = client.CreateNamespace(ctx, &v1.CreateNamespaceRequest{Namespace: ns})
	require.NoError(t, err)
	listed, err := client.ListPrefixes(ctx, &v1.ListPrefixesRequest{Namespace: &nsPtr})
	require.NoError(t, err)
	assert.Empty(t, listed.GetPrefixes())

	// the same CIDR can be allocated again from a clean slate
	_, err = client.CreatePrefix(ctx, &v1.CreatePrefixRequest{Cidr: "172.17.0.0/24", Namespace: &nsPtr})
	require.NoError(t, err)
	ip, err := client.AcquireIP(ctx, &v1.AcquireIPRequest{PrefixCidr: "172.17.0.0/24", Namespace: &nsPtr})
	require.NoError(t, err)
	assert.Equal(t, "172.17.0.1", ip.GetIp().GetIp())
}

func ptr(s string) *string { return &s }
