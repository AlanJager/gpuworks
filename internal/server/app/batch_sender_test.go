package app

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/batch"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/proxy"
	"gpuworks.ai/gpuworks/internal/server/proxy/storeplane"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// batchAuth hands the batch routes the gateway's verdict: batch's own
// ErrInvalidAPIKey for a refused key only, and the store's error, not a
// refusal, for a key that could not be checked.
func TestBatchAuthTellsAnUncheckedKeyFromAnInvalidOne(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	key, err := st.CreateAPIKey("batch", 0)
	if err != nil {
		t.Fatal(err)
	}
	// Registered before the proxy starts: registering a GORM callback
	// recompiles the chain the proxy's route table reads concurrently.
	var armed atomic.Bool
	const hook = "test:batch_auth_key_read"
	if err := st.DB().Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
		if armed.Load() && tx.Statement.Table == "api_keys" {
			tx.AddError(fmt.Errorf("injected leader change: %w", driver.ErrBadConn))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DB().Callback().Query().Remove(hook) })
	px := proxy.New(storeplane.New(st), noServingNetworks{}, nil, nil, 0)
	t.Cleanup(px.Close)
	authenticate := batchAuth(px)
	request := func(key string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/v1/batches", nil)
		if key != "" {
			r.Header.Set("Authorization", "Bearer "+key)
		}
		return r
	}
	if owner, err := authenticate(request(key)); err != nil || owner.APIKeyID == 0 {
		t.Fatalf("valid key = %+v, %v", owner, err)
	}
	for _, presented := range []string{"", "gpw_bogus_secret", key + "x"} {
		if _, err := authenticate(request(presented)); !errors.Is(err, batch.ErrInvalidAPIKey) {
			t.Errorf("key %q = %v, want batch.ErrInvalidAPIKey", presented, err)
		}
	}
	// The key of a disabled account is batch's ErrUserDisabled, not an
	// invalid key and not a store failure.
	owner := store.User{TenantID: store.DefaultTenantID, Username: "dora", PasswordHash: "x", Role: "user"}
	if err := st.DB().Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	disabledKey, err := st.CreateAPIKey("dora", owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableUser(owner.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := authenticate(request(disabledKey)); !errors.Is(err, batch.ErrUserDisabled) || errors.Is(err, batch.ErrInvalidAPIKey) {
		t.Errorf("disabled account's key = %v, want batch.ErrUserDisabled", err)
	}
	armed.Store(true)
	// A key not checked before, so no cached check can answer for it.
	other, err := st.CreateAPIKey("batch-other", 0)
	if err != nil {
		t.Fatal(err)
	}
	unchecked, err := authenticate(request(other))
	if err == nil || errors.Is(err, batch.ErrInvalidAPIKey) || unchecked != (batch.Owner{}) {
		t.Fatalf("key the store cannot check = %+v, %v; want the store's error", unchecked, err)
	}
}
