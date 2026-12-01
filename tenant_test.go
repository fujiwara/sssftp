package sssftp

import (
	"errors"
	"sync"
	"testing"

	"github.com/pkg/sftp"
)

func TestTenantUse(t *testing.T) {
	var counts tenantCounts
	limits := TenantLimits{MaxConnections: 2, MaxUploads: 1, MaxOpenFiles: 3}
	a := newTenantUse(&counts, &Session{Tenant: "a", TenantLimits: limits})
	sameTenant := newTenantUse(&counts, &Session{Tenant: "a", TenantLimits: limits})
	b := newTenantUse(&counts, &Session{Tenant: "b", TenantLimits: limits})

	// Connections are counted over all sessions of the tenant.
	releaseFirst, ok := a.acquireConn()
	if !ok {
		t.Fatal("the first connection of a tenant was refused")
	}
	if _, ok := sameTenant.acquireConn(); !ok {
		t.Fatal("the second connection of a tenant was refused")
	}
	if _, ok := a.acquireConn(); ok {
		t.Error("a connection past the tenant's limit was allowed")
	}
	if _, ok := b.acquireConn(); !ok {
		t.Error("a connection of another tenant was refused")
	}
	releaseFirst()
	if _, ok := sameTenant.acquireConn(); !ok {
		t.Error("a connection was refused after one of the tenant was released")
	}

	// Uploads and open files are counted apart from each other.
	releaseUpload, err := a.acquireUpload()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sameTenant.acquireUpload(); !errors.Is(err, ErrLimitExceeded) || !errors.Is(err, sftp.ErrSSHFxFailure) {
		t.Errorf("an upload past the tenant's limit gave %v, want an SFTP failure that is a limit", err)
	}
	for i := range 3 {
		if _, err := a.acquireFile(); err != nil {
			t.Fatalf("open file %d: %v", i+1, err)
		}
	}
	if _, err := sameTenant.acquireFile(); !errors.Is(err, ErrLimitExceeded) {
		t.Errorf("an open file past the tenant's limit gave %v, want a limit error", err)
	}
	releaseUpload()
	if _, err := sameTenant.acquireUpload(); err != nil {
		t.Errorf("an upload after one of the tenant ended: %v", err)
	}
}

// Each check is made with the limits of the session that asks.
func TestTenantUseWithChangedLimits(t *testing.T) {
	var counts tenantCounts
	before := newTenantUse(&counts, &Session{Tenant: "a", TenantLimits: TenantLimits{MaxConnections: 2}})
	raised := newTenantUse(&counts, &Session{Tenant: "a", TenantLimits: TenantLimits{MaxConnections: 4}})
	lowered := newTenantUse(&counts, &Session{Tenant: "a", TenantLimits: TenantLimits{MaxConnections: 1}})
	unlimited := newTenantUse(&counts, &Session{Tenant: "a"})

	for range 2 {
		if _, ok := before.acquireConn(); !ok {
			t.Fatal("a connection within the limit was refused")
		}
	}
	if _, ok := before.acquireConn(); ok {
		t.Error("a third connection was allowed with a limit of 2")
	}
	// The same tenant, logging in after its limit was raised.
	if _, ok := raised.acquireConn(); !ok {
		t.Error("a third connection was refused with a limit of 4")
	}
	// And after it was lowered: what is connected stays, nothing more is let in.
	if _, ok := lowered.acquireConn(); ok {
		t.Error("a connection was allowed with a limit of 1 and three connected")
	}
	// A session that names the tenant without limits is counted, not limited.
	if _, ok := unlimited.acquireConn(); !ok {
		t.Error("a connection without a limit was refused")
	}
	if _, ok := raised.acquireConn(); ok {
		t.Error("a fifth connection was allowed with a limit of 4")
	}
}

// A session without a tenant is neither counted nor limited.
func TestTenantUseWithoutTenant(t *testing.T) {
	var counts tenantCounts
	none := newTenantUse(&counts, &Session{TenantLimits: TenantLimits{MaxConnections: 1, MaxUploads: 1, MaxOpenFiles: 1}})
	for range 5 {
		if _, ok := none.acquireConn(); !ok {
			t.Fatal("a connection without a tenant was refused")
		}
		if _, err := none.acquireUpload(); err != nil {
			t.Fatal(err)
		}
		if _, err := none.acquireFile(); err != nil {
			t.Fatal(err)
		}
	}
	if len(counts.tenants) != 0 {
		t.Errorf("%d tenants are counted, want none", len(counts.tenants))
	}
}

// A tenant with nothing in use is forgotten, and counting is safe from
// many connections at once.
func TestTenantCountsConcurrent(t *testing.T) {
	var counts tenantCounts
	use := newTenantUse(&counts, &Session{Tenant: "a", TenantLimits: TenantLimits{MaxOpenFiles: 10}})
	var wg sync.WaitGroup
	var mu sync.Mutex
	most, open := 0, 0
	for range 50 {
		wg.Go(func() {
			for range 200 {
				release, err := use.acquireFile()
				if err != nil {
					continue
				}
				mu.Lock()
				open++
				most = max(most, open)
				mu.Unlock()
				mu.Lock()
				open--
				mu.Unlock()
				release()
			}
		})
	}
	wg.Wait()
	if most > 10 {
		t.Errorf("%d files were open at once, past the limit of 10", most)
	}
	if len(counts.tenants) != 0 {
		t.Errorf("%d tenants are kept with nothing in use", len(counts.tenants))
	}
}
