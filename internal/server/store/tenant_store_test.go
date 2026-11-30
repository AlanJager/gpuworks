package store

import (
	"errors"
	"testing"
)

// secondTenant writes tenant 2: nothing creates tenants yet, so the test does.
func secondTenant(t *testing.T, st *Store) *TenantStore {
	t.Helper()
	if err := st.DB().Create(&Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	return st.InTenant(2)
}

// The same username and the same (source, subject) are two accounts in two
// tenants, and neither tenant's handle sees the other's.
func TestTenantsKeepTheirOwnAccountsAndIdentities(t *testing.T) {
	st := openUserIdentitiesStore(t)
	first := st.InTenant(DefaultTenantID)
	second := secondTenant(t, st)
	if first.Tenant() != DefaultTenantID || second.Tenant() != 2 {
		t.Fatalf("handles answer for %d and %d", first.Tenant(), second.Tenant())
	}

	carol1, link1, err := st.CreateExternalUser("carol", "acme", "corp:9")
	if err != nil {
		t.Fatal(err)
	}
	if carol1.TenantID != DefaultTenantID || link1.TenantID != DefaultTenantID {
		t.Fatalf("the Store's account is in tenant %d, its link in %d", carol1.TenantID, link1.TenantID)
	}
	carol2, link2, err := second.CreateExternalUser("carol", "acme", "corp:9")
	if err != nil {
		t.Fatalf("carol in the second tenant: %v", err)
	}
	if carol2.TenantID != 2 || link2.TenantID != 2 || carol2.ID == carol1.ID {
		t.Fatalf("second carol = %+v link %+v", carol2, link2)
	}
	if _, _, err := second.CreateExternalUser("carol", "acme", "corp:10"); !errors.Is(err, ErrUsernameTaken) {
		t.Fatalf("a second carol in one tenant = %v, want ErrUsernameTaken", err)
	}
	if _, _, err := second.CreateExternalUser("dave", "acme", "corp:9"); !errors.Is(err, ErrIdentityTaken) {
		t.Fatalf("a second acme corp:9 in one tenant = %v, want ErrIdentityTaken", err)
	}

	if u, err := first.FindUserByIdentity("acme", "corp:9"); err != nil || u.ID != carol1.ID {
		t.Fatalf("first tenant's acme corp:9 = %+v, %v", u, err)
	}
	if u, err := second.FindUserByIdentity("acme", "corp:9"); err != nil || u.ID != carol2.ID {
		t.Fatalf("second tenant's acme corp:9 = %+v, %v", u, err)
	}
	// An id of another tenant reads as missing, on every path that takes one.
	if _, err := first.UserByID(carol2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("first tenant reading the second's account = %v, want ErrNotFound", err)
	}
	if _, err := first.DisableUser(carol2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("first tenant disabling the second's account = %v, want ErrNotFound", err)
	}
	if _, err := first.EnableUser(carol2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("first tenant enabling the second's account = %v, want ErrNotFound", err)
	}
	if _, err := first.LinkIdentity(carol2.ID, "acme", "corp:11"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("first tenant linking the second's account = %v, want ErrNotFound", err)
	}
	if _, err := first.UnlinkIdentity(carol2.ID, link2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("first tenant unlinking the second's link = %v, want ErrNotFound", err)
	}
	if links, err := first.ExternalIdentities(carol2.ID); err != nil || len(links) != 0 {
		t.Fatalf("first tenant listing the second's links = %v, %v", links, err)
	}

	users1, err := first.ListUsers()
	if err != nil {
		t.Fatal(err)
	}
	users2, err := second.ListUsers()
	if err != nil {
		t.Fatal(err)
	}
	if len(users1) != 2 || len(users2) != 1 || users2[0].ID != carol2.ID {
		t.Fatalf("first tenant lists %d accounts, second %+v", len(users1), users2)
	}
	page, next, err := second.AccountsBySource("acme", 0, 10)
	if err != nil || next != 0 || len(page) != 1 || page[0].UserID != carol2.ID {
		t.Fatalf("second tenant's acme accounts = %+v next %d err %v", page, next, err)
	}

	// A connector's write in one tenant leaves the other tenant's person alone.
	if _, err := second.DisableLinkedAccount("acme", "corp:9"); err != nil {
		t.Fatal(err)
	}
	if _, err := first.FindUserByIdentity("acme", "corp:9"); err != nil {
		t.Fatalf("disabling in the second tenant reached the first: %v", err)
	}
	if _, err := second.FindUserByIdentity("acme", "corp:9"); !errors.Is(err, ErrUserDisabled) {
		t.Fatalf("second tenant's disabled account = %v, want ErrUserDisabled", err)
	}
	if _, err := second.RenameLinkedAccount("acme", "corp:9", "admin"); err != nil {
		t.Fatalf("renaming to a username only another tenant has: %v", err)
	}
	if _, err := first.AuthenticateUser("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatalf("the first tenant's admin no longer signs in: %v", err)
	}
	if _, err := second.AuthenticateUser("admin", "gpuworks-test-password-2026"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the second tenant's admin (no password) signed in: %v", err)
	}
}

// The floor of enabled local administrators is counted in the account's
// tenant: another tenant's local administrator does not keep the last one of
// this tenant disableable. ADR 0089 leaves platform and tenant administrators
// to a later step; this pins today's choice.
func TestLocalAdministratorFloorIsCountedInTheTenant(t *testing.T) {
	st := openUserIdentitiesStore(t)
	secondTenant(t, st)
	var admin User
	if err := st.DB().Where("username = ?", "admin").First(&admin).Error; err != nil {
		t.Fatal(err)
	}
	other := &User{TenantID: 2, Username: "admin", PasswordHash: admin.PasswordHash, Role: "admin", LocalAdmin: true}
	if err := st.DB().Create(other).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableUser(admin.ID); !errors.Is(err, ErrLastLocalAdmin) {
		t.Fatalf("disabling the default tenant's only local administrator = %v, want ErrLastLocalAdmin", err)
	}
}
