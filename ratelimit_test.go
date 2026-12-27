package sssftp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pkg/sftp"
)

func TestBucket(t *testing.T) {
	start := time.Unix(1000, 0)
	at := func(seconds float64) time.Time { return start.Add(time.Duration(seconds * float64(time.Second))) }

	var b bucket
	// no rate, no limit
	if d := b.take(1<<40, at(0)); d != 0 {
		t.Errorf("a bucket without a rate made a taker wait %v", d)
	}

	// a second of the rate is there at once, and no more
	b.setRate(100, at(0))
	for _, c := range []struct {
		n    int64
		at   float64
		wait time.Duration
	}{
		{60, 0, 0},
		{40, 0, 0},
		{50, 0, 500 * time.Millisecond},     // 50 owed
		{50, 0, time.Second},                // behind the one that waits
		{10, 1, 100 * time.Millisecond},     // the debt is paid at 1, and this is new
		{0, 1, 100 * time.Millisecond},      // nothing taken, and the debt is seen
		{100, 60, 0},                        // long idle: full again
		{1, 60, 10 * time.Millisecond},      // and no fuller than a second
		{1000, 61, 9010 * time.Millisecond}, // more than it holds is waited for
	} {
		if d := b.take(c.n, at(c.at)); d != c.wait {
			t.Errorf("take(%d) at %vs waits %v, want %v", c.n, c.at, d, c.wait)
		}
	}

	// A rate that changes: what is owed stays owed, and is paid at the
	// new rate.
	var c bucket
	c.setRate(100, at(0))
	c.take(200, at(0)) // 100 owed
	c.setRate(1000, at(0))
	if d := c.take(0, at(0)); d != 100*time.Millisecond {
		t.Errorf("after the rate was raised, the debt takes %v, want 100ms", d)
	}
	// lowered: no more than a second of the new rate is kept
	c.setRate(1000, at(10))
	c.setRate(10, at(10))
	if d := c.take(20, at(10)); d != time.Second {
		t.Errorf("after the rate was lowered, 20 take %v, want 1s", d)
	}
	// to no limit and back: a full bucket
	c.setRate(0, at(10))
	if d := c.take(1<<40, at(10)); d != 0 {
		t.Errorf("a bucket whose rate was taken away made a taker wait %v", d)
	}
	c.setRate(10, at(10))
	if d := c.take(10, at(10)); d != 0 {
		t.Errorf("a bucket that got a rate again made its first taker wait %v", d)
	}
}

func TestRateGroups(t *testing.T) {
	var groups rateGroups
	a1, leaveA1 := groups.join("a", 100, 0, 0)
	a2, leaveA2 := groups.join("a", 100, 0, 0)
	b, leaveB := groups.join("b", 100, 0, 0)
	if a1 != a2 {
		t.Error("two connections of a name have two groups")
	}
	if a1 == b {
		t.Error("two names share a group")
	}
	now := time.Now()
	a1.upload.take(100, now)
	if d := a2.upload.take(100, now); d <= 0 {
		t.Error("the second connection of a group did not wait for what the first took")
	}
	if d := b.upload.take(100, now); d != 0 {
		t.Errorf("another group waited %v for what the first took", d)
	}
	if d := a1.download.take(1<<40, now); d != 0 {
		t.Errorf("a direction without a rate waited %v", d)
	}

	// the rates of the connection that joined last are those of all
	a3, leaveA3 := groups.join("a", 0, 50, 0)
	if a3 != a1 {
		t.Fatal("a third connection has a group of its own")
	}
	if d := a1.upload.take(1<<40, now); d != 0 {
		t.Errorf("the upload rate was taken away by a later login, and a taker waited %v", d)
	}
	a1.download.take(50, now)
	if d := a2.download.take(50, now); d <= 0 {
		t.Error("the download rate a later login brought does not hold for the earlier connections")
	}

	leaveA1()
	leaveA2()
	if len(groups.groups) != 2 {
		t.Errorf("%d groups are kept while both have connections", len(groups.groups))
	}
	leaveA3()
	leaveB()
	if len(groups.groups) != 0 {
		t.Errorf("%d groups are kept without connections", len(groups.groups))
	}
	// a name that comes back starts anew
	again, leave := groups.join("a", 100, 0, 0)
	defer leave()
	if d := again.upload.take(100, now); d != 0 {
		t.Errorf("a group that was made anew made its first taker wait %v", d)
	}
}

func TestThrottle(t *testing.T) {
	// nothing to wait for without a throttle
	var none *throttle
	if d, ok := none.upload(1 << 30); d != 0 || !ok {
		t.Errorf("a nil throttle: waited %v, ok %v", d, ok)
	}

	synctest.Test(t, func(t *testing.T) {
		var groups rateGroups
		tenant, leave := groups.join("tenant", 1000, 2000, 0)
		defer leave()
		user, leaveUser := groups.join("user", 500, 0, 0)
		defer leaveUser()
		done := make(chan struct{})
		th := &throttle{groups: []*rateGroup{tenant}, done: done}

		start := time.Now()
		for range 5 {
			if _, ok := th.upload(1000); !ok {
				t.Fatal("the wait was ended")
			}
		}
		// the first second is in the bucket
		if d := time.Since(start); d != 4*time.Second {
			t.Errorf("5000 bytes at 1000 a second took %v, want 4s", d)
		}
		// the directions have a bucket each
		start = time.Now()
		waited, _ := th.download(4000)
		if d := time.Since(start); d != time.Second || waited != d {
			t.Errorf("4000 bytes down at 2000 a second took %v and reported %v, want 1s", d, waited)
		}

		// Two groups: the slower of them is the rate.
		time.Sleep(time.Minute)
		both := &throttle{groups: []*rateGroup{tenant, user}, done: done}
		start = time.Now()
		for range 6 {
			both.upload(500)
		}
		if d := time.Since(start); d != 5*time.Second {
			t.Errorf("3000 bytes through 1000 and 500 a second took %v, want 5s", d)
		}

		// Operations have a bucket of their own, and are counted one by
		// one.
		ops, leaveOps := groups.join("ops", 0, 0, 4)
		defer leaveOps()
		slow := &throttle{groups: []*rateGroup{ops}, done: done}
		start = time.Now()
		for range 12 {
			if _, ok := slow.operation(); !ok {
				t.Fatal("the wait was ended")
			}
		}
		if d := time.Since(start); d != 2*time.Second {
			t.Errorf("12 operations at 4 a second took %v, want 2s", d)
		}
		if d, _ := slow.upload(1 << 30); d != 0 {
			t.Errorf("bytes waited %v for the rate of operations", d)
		}

		// A wait ends with the connection.
		time.Sleep(time.Minute)
		th.upload(1000)
		result := make(chan bool)
		go func() {
			_, ok := th.upload(100_000)
			result <- ok
		}()
		synctest.Wait()
		start = time.Now()
		close(done)
		if ok := <-result; ok {
			t.Error("a wait went on to its end after the connection had ended")
		}
		if d := time.Since(start); d != 0 {
			t.Errorf("the wait ended %v after the connection", d)
		}
	})
}

func TestWaitTime(t *testing.T) {
	start := time.Unix(1000, 0)
	at := func(s int) time.Time { return start.Add(time.Duration(s) * time.Second) }
	var w waitTime
	for _, c := range []struct {
		start, seconds, total int
	}{
		{0, 0, 0},
		{0, 2, 2},
		{0, 5, 5},  // at the same time, and longer
		{1, 2, 5},  // within the others
		{4, 3, 7},  // begins within, ends after
		{10, 1, 8}, // after a pause
	} {
		w.add(at(c.start), time.Duration(c.seconds)*time.Second)
		if got := w.load(); got != time.Duration(c.total)*time.Second {
			t.Errorf("after a wait of %ds at %ds: %v, want %ds", c.seconds, c.start, got, c.total)
		}
	}
}

// An upload and a download with a rate take the time the rate allows, and
// say how long they waited.
func TestTransfersWithARate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var groups rateGroups
		group, leave := groups.join("tenant", 1000, 1000, 0)
		defer leave()
		done := make(chan struct{})
		th := &throttle{groups: []*rateGroup{group}, done: done}
		data := randomBytes(t, 5000)

		api := newFakeUploadAPI()
		u := newUploader(t.Context(), api, "bucket", "key", uploadConfig{partSize: 2000, concurrency: 2, reorderLimit: 4000}, nil)
		u.throttle = th
		start := time.Now()
		for off := 0; off < len(data); off += 500 {
			if _, err := u.WriteAt(data[off:off+500], int64(off)); err != nil {
				t.Fatal(err)
			}
		}
		if d := time.Since(start); d != 4*time.Second {
			t.Errorf("an upload of 5000 bytes at 1000 a second took %v, want 4s", d)
		}
		if err := u.Close(); err != nil {
			t.Fatal(err)
		}
		if d := u.throttled.load(); d != 4*time.Second {
			t.Errorf("the upload says it waited %v, want 4s", d)
		}
		if !bytes.Equal(api.objects["key"], data) {
			t.Error("the object is not what was written")
		}

		time.Sleep(time.Minute)
		r := newReader(t.Context(), &fakeGetObjectAPI{data: data}, "bucket", "key", int64(len(data)), nil)
		r.throttle = th
		start = time.Now()
		var got []byte
		buf := make([]byte, 800)
		for off := 0; ; off += len(buf) {
			n, err := r.ReadAt(buf, int64(off))
			got = append(got, buf[:n]...)
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		// Not the 5600 that seven reads of 800 ask for: the last has 200
		// to give.
		if d := time.Since(start); d != 4*time.Second {
			t.Errorf("a download of 5000 bytes at 1000 a second took %v, want 4s", d)
		}
		// a read past the end waits for nothing
		start = time.Now()
		if _, err := r.ReadAt(buf, int64(len(data))); err != io.EOF || time.Since(start) != 0 {
			t.Errorf("a read at the end: %v after %v", err, time.Since(start))
		}
		if !bytes.Equal(got, data) {
			t.Error("what was read is not the object")
		}
		if d := r.throttled.load(); d != 4*time.Second {
			t.Errorf("the download says it waited %v, want 4s", d)
		}

		// The connection ends while a read and a write wait.
		u2 := newUploader(t.Context(), api, "bucket", "key2", uploadConfig{partSize: 2000, concurrency: 2, reorderLimit: 4000}, nil)
		u2.throttle = th
		errs := make(chan error)
		go func() {
			_, err := u2.WriteAt(make([]byte, 100_000), 0)
			errs <- err
		}()
		go func() {
			_, err := r.ReadAt(make([]byte, 5000), 0)
			errs <- err
		}()
		synctest.Wait()
		close(done)
		for range 2 {
			if err := <-errs; !errors.Is(err, sftp.ErrSSHFxConnectionLost) {
				t.Errorf("a transfer that waited when the connection ended: %v", err)
			}
		}
		u2.Close()
		r.Close()
	})
}

// The user file of the reference server has the rates of a tenant.
func TestStaticTenantRates(t *testing.T) {
	var u StaticUser
	if err := json.Unmarshal([]byte(`{"name": "a", "tenant": "acme",
		"tenant_limits": {"max_uploads": 5, "upload_bytes_per_second": 1048576, "download_bytes_per_second": 2097152, "operations_per_second": 50}}`), &u); err != nil {
		t.Fatal(err)
	}
	want := TenantLimits{MaxUploads: 5, UploadBytesPerSecond: 1 << 20, DownloadBytesPerSecond: 2 << 20, OperationsPerSecond: 50}
	if got := TenantLimits(u.TenantLimits); got != want {
		t.Errorf("the limits are %+v, want %+v", got, want)
	}
}

// recordingObserver keeps the results of the operations it is told of.
type recordingObserver struct {
	noopObserver
	results []OperationResult
}

func (o *recordingObserver) OperationStarted(ctx context.Context, _ *Operation) (context.Context, func(OperationResult)) {
	return ctx, func(res OperationResult) { o.results = append(o.results, res) }
}

// An operation waits for the rate of operations before it begins, within
// what the observer sees of it, and says how long.
func TestOperationsWithARate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var groups rateGroups
		group, leave := groups.join("tenant", 0, 0, 2)
		defer leave()
		done := make(chan struct{})
		obs := &recordingObserver{}
		h := &handler{observer: obs, throttle: &throttle{groups: []*rateGroup{group}, done: done}}

		start := time.Now()
		for _, name := range []string{OpStat, OpList, OpSetstat, OpRead, OpSetstat, OpRemove} {
			ctx, end := h.observeResult(t.Context(), name, "/bucket/file", "")
			if ctx.Err() != nil {
				t.Fatalf("%s: the context of the operation is done", name)
			}
			end(OperationResult{})
		}
		// Two are there at once, and the changes of attributes are not
		// counted: the third waits half a second and the fourth another.
		if d := time.Since(start); d != time.Second {
			t.Errorf("four operations at two a second took %v, want 1s", d)
		}
		var waited []time.Duration
		for _, res := range obs.results {
			waited = append(waited, res.Throttled)
		}
		half := 500 * time.Millisecond
		if want := []time.Duration{0, 0, 0, half, 0, half}; !slices.Equal(waited, want) {
			t.Errorf("the operations say they waited %v, want %v", waited, want)
		}

		// What a transfer waited is added to what its open waited.
		_, end := h.observeResult(t.Context(), OpWrite, "/bucket/file", "")
		end(OperationResult{Throttled: time.Second})
		if got := obs.results[len(obs.results)-1].Throttled; got != time.Second+half {
			t.Errorf("a write whose open waited 500ms and whose data 1s says %v", got)
		}

		// The connection ends while an operation waits: it gets a context
		// that is done, so that the storage service is not asked.
		result := make(chan error)
		go func() {
			ctx, end := h.observeResult(t.Context(), OpStat, "/bucket/file", "")
			end(OperationResult{})
			result <- ctx.Err()
		}()
		synctest.Wait()
		close(done)
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Errorf("the context of an operation that waited when the connection ended: %v", err)
		}

		// A connection without rates waits for nothing.
		h = &handler{observer: obs}
		start = time.Now()
		for range 100 {
			_, end := h.observeResult(t.Context(), OpStat, "/bucket/file", "")
			end(OperationResult{})
		}
		if d := time.Since(start); d != 0 {
			t.Errorf("operations without a rate took %v", d)
		}
	})
}
