package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// TestSuperadminBackfillRunsOnce is guard 1a: a volume that predates the column
// promotes its existing accounts exactly once. A later boot must not promote
// anything, which is the difference between a migration and a permanent
// escalation.
func TestSuperadminBackfillRunsOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// Recreate the pre-column shape: an account that existed before the upgrade,
	// and no sentinel yet.
	hash, err := HashPassword("legacy-password")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	now := time.Now().Unix()
	if _, err := st.wdb.Exec(`INSERT INTO users (email, pw_hash, created_at, sessions_valid_after, is_superadmin)
		VALUES (?, ?, ?, 0, 0)`, "old@example.com", hash, now); err != nil {
		t.Fatalf("seed legacy user: %v", err)
	}
	if _, err := st.wdb.Exec(`DELETE FROM settings WHERE key = ?`, SettingTenancyMigrated); err != nil {
		t.Fatalf("clear sentinel: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	st2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	u, err := st2.UserByEmail("old@example.com")
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if !u.IsSuperadmin {
		t.Fatal("a pre-existing account must be promoted by the one-time backfill")
	}
	if v, err := st2.Setting(SettingTenancyMigrated); err != nil || v != "1" {
		t.Fatalf("sentinel = %q (%v), want 1", v, err)
	}

	// The second boot is the guard: a client account created now must stay a
	// client, and the sentinel must not fire again.
	org, err := st2.CreateOrg("Client A", "client-a")
	if err != nil {
		t.Fatalf("create org: %v", err)
	}
	if _, err := st2.CreateOrgUser("viewer@example.com", "client-password", org, RoleViewer); err != nil {
		t.Fatalf("create client user: %v", err)
	}
	st2.Close()

	st3, err := Open(path)
	if err != nil {
		t.Fatalf("second reopen: %v", err)
	}
	defer st3.Close()
	v, err := st3.UserByEmail("viewer@example.com")
	if err != nil {
		t.Fatalf("read viewer: %v", err)
	}
	if v.IsSuperadmin {
		t.Fatal("a client account must never be promoted by a later boot")
	}
}

// TestSeedMembershipsSkipsClientAccounts is the SeedMemberships regression: the
// old statement made EVERY account an owner of the default org on every boot,
// which would have turned each client viewer into an operator or upgrader.
func TestSeedMembershipsSkipsClientAccounts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seed.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	org, err := st.CreateOrg("Client B", "client-b")
	if err != nil {
		t.Fatalf("create org: %v", err)
	}
	id, err := st.CreateOrgUser("viewer-b@example.com", "client-password", org, RoleViewer)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	st2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	role, err := st2.UserRoleInOrg(id, DefaultOrgID)
	if err != nil {
		t.Fatalf("role in default org: %v", err)
	}
	if role != "" {
		t.Fatalf("client account holds %q in the default org after a restart, want no membership", role)
	}
	if role, err := st2.UserRoleInOrg(id, org); err != nil || role != RoleViewer {
		t.Fatalf("role in its own org = %q (%v), want viewer", role, err)
	}
}

// TestMembershipChangesRevokeSessions is guard 6 at the store layer: a role
// change, a removal or a delete must move the session epoch, or the stateless
// cookie stays valid until it expires.
func TestMembershipChangesRevokeSessions(t *testing.T) {
	st := newTestStore(t)
	org, err := st.CreateOrg("Client A", "client-a")
	if err != nil {
		t.Fatalf("create org: %v", err)
	}
	id, err := st.CreateOrgUser("member@example.com", "client-password", org, RoleOwner)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	// A zero epoch accepts any cookie issued this century; every change below must
	// push it forward.
	if _, err := st.wdb.Exec(`UPDATE users SET sessions_valid_after = 0 WHERE id = ?`, id); err != nil {
		t.Fatalf("reset epoch: %v", err)
	}

	if err := st.UpdateOrgMemberRole(org, id, RoleViewer); err != nil {
		t.Fatalf("downgrade: %v", err)
	}
	if epoch, _ := st.SessionEpoch("member@example.com"); epoch == 0 {
		t.Fatal("a downgrade must revoke live sessions")
	}

	if _, err := st.wdb.Exec(`UPDATE users SET sessions_valid_after = 0 WHERE id = ?`, id); err != nil {
		t.Fatalf("reset epoch: %v", err)
	}
	if err := st.RemoveOrgMember(org, id); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if epoch, _ := st.SessionEpoch("member@example.com"); epoch == 0 {
		t.Fatal("a removed membership must revoke live sessions")
	}

	if err := st.DeleteUser(id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	// A deleted account resolves to a revoked epoch by construction, so the next
	// request cannot authenticate.
	if _, err := st.UserByEmail("member@example.com"); err == nil {
		t.Fatal("a deleted account must not resolve")
	}
}

// TestLastSuperadminIsProtected is guard 7.
func TestLastSuperadminIsProtected(t *testing.T) {
	st := newTestStore(t)
	hash, err := HashPassword("admin-password")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if _, err := st.CreateUserIfNone("boss@example.com", hash); err != nil {
		t.Fatalf("create first admin: %v", err)
	}
	u, err := st.UserByEmail("boss@example.com")
	if err != nil {
		t.Fatalf("read admin: %v", err)
	}
	if !u.IsSuperadmin {
		t.Fatal("the first-run account must be a super-admin")
	}
	if err := st.SetSuperadmin(u.ID, false); !errors.Is(err, ErrLastSuperadmin) {
		t.Fatalf("demoting the last super-admin = %v, want ErrLastSuperadmin", err)
	}
	if err := st.DeleteUser(u.ID); !errors.Is(err, ErrLastSuperadmin) {
		t.Fatalf("deleting the last super-admin = %v, want ErrLastSuperadmin", err)
	}

	// A second super-admin makes the first removable, so the guard cannot wedge an
	// install into never being able to rotate its operator account.
	org, err := st.CreateOrg("Second", "second")
	if err != nil {
		t.Fatalf("create org: %v", err)
	}
	second, err := st.CreateOrgUser("second@example.com", "second-password", org, RoleOwner)
	if err != nil {
		t.Fatalf("create second: %v", err)
	}
	if err := st.SetSuperadmin(second, true); err != nil {
		t.Fatalf("promote second: %v", err)
	}
	if err := st.DeleteUser(u.ID); err != nil {
		t.Fatalf("deleting an operator while another remains: %v", err)
	}
}
