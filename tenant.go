package sssftp

import (
	"errors"
	"fmt"
	"sync"

	"github.com/pkg/sftp"
)

// ErrLimitExceeded is in the chain of the error an open is refused with
// because a limit was reached: of the connection (Server.MaxOpenFiles), of
// the server (Server.MaxUploads), or of the tenant (TenantLimits). An
// Observer can tell these refusals from other failures by it.
var ErrLimitExceeded = errors.New("limit exceeded")

// TenantLimits are the limits of a tenant: of all its users and all their
// connections together. A value of zero means no limit of that kind.
type TenantLimits struct {
	// MaxConnections is the number of connections the tenant may have at
	// once. A login past it authenticates and is then closed.
	MaxConnections int
	// MaxUploads is the number of uploads, files open for writing, the
	// tenant may have in progress at once. An open for writing past it
	// is refused.
	MaxUploads int
	// MaxOpenFiles is the number of files and directories the tenant may
	// have open at once. An open past it is refused.
	MaxOpenFiles int
	// UploadBytesPerSecond is how fast the tenant may send the data of
	// files, over all its uploads. A write past it waits: the client is
	// answered later, and so sends more slowly.
	//
	// The rate holds over time. Up to a second of it that was not used
	// can be sent at once.
	UploadBytesPerSecond int64
	// DownloadBytesPerSecond is how fast the tenant may be sent the data
	// of files, over all its downloads, as UploadBytesPerSecond.
	//
	// The two rates of a tenant are those of the session that logged in
	// last, for all its connections, and not those of each session as
	// with the limits above: a rate is shared.
	DownloadBytesPerSecond int64
	// OperationsPerSecond is how many operations the tenant may begin in
	// a second, over all its connections: what an Observer is told of
	// as an Operation, but for a change of attributes, which is ignored.
	// An open of a file or a directory is one, whatever is read or
	// written of it afterwards, a stat is one, and so is a removal or a
	// rename. An operation past the rate waits. As with the rates of
	// bytes, a second of it can be used at once, and the rate is that of
	// the session that logged in last.
	//
	// It bounds the calls a tenant causes to the storage service only
	// loosely: an operation is one call or a few, and a listing one for
	// every thousand entries.
	OperationsPerSecond int
}

// Errors an open is refused with because of a limit of the tenant.
var (
	errTenantUploads = fmt.Errorf("too many uploads in progress for the tenant: %w", errors.Join(sftp.ErrSSHFxFailure, ErrLimitExceeded))
	errTenantFiles   = fmt.Errorf("too many open files for the tenant: %w", errors.Join(sftp.ErrSSHFxFailure, ErrLimitExceeded))
)

// tenantCount is what a tenant has in use.
type tenantCount struct {
	conns, uploads, files int
}

// tenantCounts counts what each tenant has in use on a Server. The zero
// value is ready to use.
type tenantCounts struct {
	mu      sync.Mutex
	tenants map[string]*tenantCount
}

// acquire adds one to what pick selects of the tenant's count, unless that
// has reached max. A max of zero or less means no limit. It returns the
// function that takes the one away again, or nil if max was reached.
func (t *tenantCounts) acquire(tenant string, max int, pick func(*tenantCount) *int) (release func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	count := t.tenants[tenant]
	if count == nil {
		count = &tenantCount{}
	}
	n := pick(count)
	if max > 0 && *n >= max {
		return nil
	}
	*n++
	if t.tenants == nil {
		t.tenants = make(map[string]*tenantCount)
	}
	t.tenants[tenant] = count
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		*n--
		// a tenant with nothing in use is not kept
		if *count == (tenantCount{}) {
			delete(t.tenants, tenant)
		}
	}
}

// tenantUse is the view one connection has of its tenant's limits: the
// tenant and the limits its Session came with. Limits can differ between
// two sessions of a tenant, when they have changed between two logins.
// Each check compares what the tenant has in use now with the limits of
// the session that asks.
//
// A nil *tenantUse, of a session without a tenant, limits nothing.
type tenantUse struct {
	counts *tenantCounts
	tenant string
	limits TenantLimits
}

func newTenantUse(counts *tenantCounts, sess *Session) *tenantUse {
	if sess.Tenant == "" {
		return nil
	}
	return &tenantUse{counts: counts, tenant: sess.Tenant, limits: sess.TenantLimits}
}

func noRelease() {}

// acquireConn counts a connection of the tenant. It reports false when the
// tenant has as many as it may.
func (u *tenantUse) acquireConn() (release func(), ok bool) {
	if u == nil {
		return noRelease, true
	}
	release = u.counts.acquire(u.tenant, u.limits.MaxConnections, func(c *tenantCount) *int { return &c.conns })
	return release, release != nil
}

// acquireUpload counts an upload of the tenant.
func (u *tenantUse) acquireUpload() (release func(), err error) {
	if u == nil {
		return noRelease, nil
	}
	release = u.counts.acquire(u.tenant, u.limits.MaxUploads, func(c *tenantCount) *int { return &c.uploads })
	if release == nil {
		return nil, errTenantUploads
	}
	return release, nil
}

// acquireFile counts an open file or directory of the tenant.
func (u *tenantUse) acquireFile() (release func(), err error) {
	if u == nil {
		return noRelease, nil
	}
	release = u.counts.acquire(u.tenant, u.limits.MaxOpenFiles, func(c *tenantCount) *int { return &c.files })
	if release == nil {
		return nil, errTenantFiles
	}
	return release, nil
}
