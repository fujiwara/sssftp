// Command chaos does to a gateway what users and operations do to it at
// their worst, and then checks what is left. See bench/README.md.
//
// Workers upload, overwrite, download, rename, remove and list files of
// their own, cut their connection in the middle of a transfer, and go on
// while the gateway is restarted under them. Every worker keeps a record of
// what each of its files may be now: for a transfer that was reported
// stored, that file; for one that was cut off, what was there before; for
// one whose outcome it could not learn, either. At the end the storage
// service is asked, and every object has to be whole and one of those.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "chaos:", err)
		os.Exit(1)
	}
}

// content is what a file was written with: the bytes follow from the seed
// and the size.
type content struct {
	seed uint64
	size int64
}

func (c content) reader() io.Reader {
	var key [32]byte
	for i := range 8 {
		key[i] = byte(c.seed >> (8 * i))
	}
	return io.LimitReader(rand.NewChaCha8(key), c.size)
}

func (c content) sum() [sha256.Size]byte {
	h := sha256.New()
	io.Copy(h, c.reader())
	return [sha256.Size]byte(h.Sum(nil))
}

func (c content) String() string { return fmt.Sprintf("%d bytes of seed %d", c.size, c.seed) }

// state is what a file may be now.
type state struct {
	// may are the contents the file may have. absent says that it may
	// also not be there.
	may    []content
	absent bool
}

// certain returns the one content the file has, if it is known to have it.
func (s state) certain() (content, bool) {
	if len(s.may) == 1 && !s.absent {
		return s.may[0], true
	}
	return content{}, false
}

func (s state) gone() bool { return len(s.may) == 0 }

func (s state) String() string {
	var parts []string
	for _, c := range s.may {
		parts = append(parts, c.String())
	}
	if s.absent {
		parts = append(parts, "absent")
	}
	return strings.Join(parts, " or ")
}

// either is the state of a file whose operation may or may not have
// happened: what it was before, or what the operation made of it.
func either(before, after state) state {
	s := state{absent: before.absent || after.absent}
	s.may = append(append(s.may, before.may...), after.may...)
	return s
}

type config struct {
	addr, user, password string
	hostKey              ssh.PublicKey
	bucket               string
	maxSize              int64
	kills                bool
}

// stats count what the workers did, for the report.
type stats struct {
	ops, failed, killed, refusedLogins atomic.Int64
	// stored counts the uploads that were reported stored.
	stored   atomic.Int64
	problems atomic.Int64
}

var problemMu sync.Mutex

func (st *stats) problem(format string, args ...any) {
	st.problems.Add(1)
	problemMu.Lock()
	defer problemMu.Unlock()
	fmt.Fprintf(os.Stderr, "PROBLEM: "+format+"\n", args...)
}

// worker is one user of the gateway with files of its own.
type worker struct {
	id    int
	cfg   *config
	rng   *rand.Rand
	st    *stats
	files map[string]state
	next  int

	tcp  net.Conn
	sshc *ssh.Client
	c    *sftp.Client
}

func (w *worker) dir() string { return fmt.Sprintf("/%s/w%02d", w.cfg.bucket, w.id) }

func (w *worker) connect() error {
	w.disconnect()
	tcp, err := net.DialTimeout("tcp", w.cfg.addr, 5*time.Second)
	if err != nil {
		return err
	}
	conn, chans, reqs, err := ssh.NewClientConn(tcp, w.cfg.addr, &ssh.ClientConfig{
		User:              w.cfg.user,
		Auth:              []ssh.AuthMethod{ssh.Password(w.cfg.password)},
		HostKeyCallback:   ssh.FixedHostKey(w.cfg.hostKey),
		HostKeyAlgorithms: []string{w.cfg.hostKey.Type()},
		Timeout:           10 * time.Second,
	})
	if err != nil {
		tcp.Close()
		return err
	}
	sshc := ssh.NewClient(conn, chans, reqs)
	// Requests of another size on every connection, and seldom one that
	// divides the buffers of the gateway evenly: with the usual 32 KiB
	// no request ever lies across the end of one.
	packet := 4096 + w.rng.IntN(32768-4096+1)
	c, err := sftp.NewClient(sshc, sftp.UseConcurrentWrites(true), sftp.MaxPacket(packet))
	if err != nil {
		sshc.Close()
		return err
	}
	w.tcp, w.sshc, w.c = tcp, sshc, c
	return nil
}

func (w *worker) disconnect() {
	if w.c != nil {
		w.c.Close()
		w.sshc.Close()
		w.tcp, w.sshc, w.c = nil, nil, nil
	}
}

// kill cuts the connection without a word, as a client that crashes or a
// network that fails does.
func (w *worker) kill() {
	if w.tcp != nil {
		w.tcp.Close()
	}
	w.st.killed.Add(1)
}

// pick returns the name of a file in a state that fits, or "".
func (w *worker) pick(fits func(state) bool) string {
	var names []string
	for name, s := range w.files {
		if fits(s) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)
	return names[w.rng.IntN(len(names))]
}

func (w *worker) newContent() content {
	size := int64(0)
	switch w.rng.IntN(10) {
	case 0: // empty
	case 1, 2, 3, 4:
		size = w.rng.Int64N(64 << 10)
	case 5, 6, 7:
		size = w.rng.Int64N(2 << 20)
	default: // several parts
		size = w.rng.Int64N(w.cfg.maxSize)
	}
	return content{seed: w.rng.Uint64(), size: size}
}

// cutAfter is a reader that cuts the connection once it has given n bytes.
type cutAfter struct {
	r    io.Reader
	n    int64
	size int64
	cut  func()
}

func (c *cutAfter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n -= int64(n)
	if c.n <= 0 && c.cut != nil {
		c.cut()
		c.cut = nil
	}
	return n, err
}

func (c *cutAfter) Len() int { return int(c.size) }

// upload writes a file, new or in place of one. With cut, the connection
// is cut somewhere in the middle, before the file is closed.
func (w *worker) upload(name string, cut bool) {
	before := w.files[name]
	if _, known := w.files[name]; !known {
		before = state{absent: true}
	}
	c := w.newContent()
	after := state{may: []content{c}}
	// until the outcome is known, it is either
	w.files[name] = either(before, after)

	f, err := w.c.Create(w.dir() + "/" + name)
	if err != nil {
		// Nothing was written: the file is as it was.
		w.files[name] = before
		w.fail(err)
		return
	}
	src := &cutAfter{r: c.reader(), n: c.size + 1, size: c.size}
	if cut {
		src.n = w.rng.Int64N(c.size + 1)
		src.cut = w.kill
	}
	_, err = f.ReadFrom(src)
	if cut {
		// The connection was cut before the close could be sent, so the
		// gateway cannot have stored the file: it is as it was. (If the
		// cut came with the very last byte, the write still failed.)
		f.Close()
		w.files[name] = before
		w.disconnect()
		return
	}
	if err != nil {
		// A write failed. The file must not be closed now: a close
		// stores what the gateway has received, which is not the file.
		// The connection is given up instead, and the file is as it was.
		w.st.failed.Add(1)
		w.tcp.Close()
		w.disconnect()
		w.files[name] = before
		return
	}
	if err := f.Close(); err != nil {
		// The close failed, or its answer was lost: the gateway may have
		// stored the file all the same.
		w.fail(err)
		return
	}
	w.files[name] = after
	w.st.stored.Add(1)
}

func (w *worker) download(name string, cut bool) {
	want, _ := w.files[name].certain()
	f, err := w.c.Open(w.dir() + "/" + name)
	if err != nil {
		w.fail(err)
		if errors.Is(err, os.ErrNotExist) {
			w.st.problem("worker %d: %s is %s and cannot be opened: %v", w.id, name, w.files[name], err)
		}
		return
	}
	defer f.Close()
	h := sha256.New()
	var dst io.Writer = h
	if cut {
		at := w.rng.Int64N(want.size + 1)
		cutDone := false
		dst = writerFunc(func(p []byte) (int, error) {
			// once: more can be written before the transfer notices
			if at -= int64(len(p)); at <= 0 && !cutDone {
				cutDone = true
				w.kill()
			}
			return h.Write(p)
		})
	}
	n, err := f.WriteTo(dst)
	if cut {
		w.disconnect()
		return
	}
	if err != nil {
		w.fail(err)
		return
	}
	if n != want.size || [sha256.Size]byte(h.Sum(nil)) != want.sum() {
		w.st.problem("worker %d: %s was downloaded as %d bytes that are not its %s", w.id, name, n, want)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func (w *worker) rename(from, to string, posix bool) {
	before, target := w.files[from], w.files[to]
	if _, known := w.files[to]; !known {
		target = state{absent: true}
	}
	// A rename is a copy and a delete, and can stop after either.
	w.files[to] = either(target, before)
	w.files[from] = either(before, state{absent: true})
	var err error
	if posix {
		err = w.c.PosixRename(w.dir()+"/"+from, w.dir()+"/"+to)
	} else {
		err = w.c.Rename(w.dir()+"/"+from, w.dir()+"/"+to)
	}
	if err != nil {
		w.fail(err)
		return
	}
	w.files[from], w.files[to] = state{absent: true}, before
}

func (w *worker) remove(name string) {
	before := w.files[name]
	w.files[name] = either(before, state{absent: true})
	if err := w.c.Remove(w.dir() + "/" + name); err != nil {
		w.fail(err)
		return
	}
	w.files[name] = state{absent: true}
}

// list compares a listing with what the worker knows for certain.
func (w *worker) list() {
	infos, err := w.c.ReadDir(w.dir())
	if err != nil {
		w.fail(err)
		return
	}
	sizes := map[string]int64{}
	for _, fi := range infos {
		sizes[fi.Name()] = fi.Size()
	}
	for name, s := range w.files {
		size, listed := sizes[name]
		if c, ok := s.certain(); ok && (!listed || size != c.size) {
			w.st.problem("worker %d: %s is %s, and the listing has it as %v (%d bytes)", w.id, name, s, listed, size)
		}
		if s.gone() && listed {
			w.st.problem("worker %d: %s is absent, and the listing has it", w.id, name)
		}
	}
	for name := range sizes {
		if _, known := w.files[name]; !known {
			w.st.problem("worker %d: the listing has %s, which was never written", w.id, name)
		}
	}
}

// fail counts an operation that failed. A connection that is of no use
// any more is given up.
func (w *worker) fail(err error) {
	w.st.failed.Add(1)
	if _, ok := errors.AsType[*sftp.StatusError](err); !ok {
		// not an answer of the server: the connection is gone
		w.disconnect()
	}
}

func (w *worker) run(ctx context.Context) {
	defer w.disconnect()
	for ctx.Err() == nil {
		if w.c == nil {
			if err := w.connect(); err != nil {
				// The gateway is restarting, or has as many connections
				// as it allows.
				w.st.refusedLogins.Add(1)
				select {
				case <-ctx.Done():
				case <-time.After(time.Duration(50+w.rng.IntN(200)) * time.Millisecond):
				}
				continue
			}
			if err := w.c.MkdirAll(w.dir()); err != nil {
				w.fail(err)
				continue
			}
		}
		w.st.ops.Add(1)
		cut := w.cfg.kills && w.rng.IntN(5) == 0
		certain := func(s state) bool { _, ok := s.certain(); return ok }
		switch op := w.rng.IntN(100); {
		case op < 35:
			w.next++
			w.upload(fmt.Sprintf("f%04d", w.next), cut)
		case op < 50:
			if name := w.pick(func(state) bool { return true }); name != "" {
				w.upload(name, cut)
			}
		case op < 70:
			if name := w.pick(certain); name != "" {
				w.download(name, cut)
			}
		case op < 82:
			if from := w.pick(certain); from != "" {
				posix := w.rng.IntN(2) == 0
				to := w.pick(func(state) bool { return true })
				if !posix || to == from || w.rng.IntN(2) == 0 {
					w.next++
					to = fmt.Sprintf("r%04d", w.next)
				}
				w.rename(from, to, posix)
			}
		case op < 92:
			if name := w.pick(func(s state) bool { return !s.gone() }); name != "" {
				w.remove(name)
			}
		default:
			w.list()
		}
		if w.c != nil && w.rng.IntN(15) == 0 {
			w.disconnect() // a client that comes and goes
		}
	}
}

func run() error {
	var (
		addr     = flag.String("addr", "127.0.0.1:2222", "address of the gateway")
		user     = flag.String("user", "", "user name (the access key ID)")
		password = flag.String("password", "", "password (the secret access key)")
		hostKey  = flag.String("host-key", "", "file with the public host key of the gateway")
		endpoint = flag.String("endpoint", "", "endpoint of the storage service, to check what is left")
		bucket   = flag.String("bucket", "chaos", "bucket the workers write to")
		workers  = flag.Int("workers", 16, "workers, each with a connection and files of its own")
		duration = flag.Duration("duration", time.Minute, "how long the workers run")
		maxSize  = flag.Int64("max-size", 24<<20, "size of the largest files in bytes")
		kills    = flag.Bool("kills", true, "cut connections in the middle of transfers")
		seed     = flag.Uint64("seed", uint64(time.Now().UnixNano()), "seed of what the workers do")
	)
	flag.Parse()
	keyLine, err := os.ReadFile(*hostKey)
	if err != nil {
		return err
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey(keyLine)
	if err != nil {
		return fmt.Errorf("host key: %w", err)
	}
	cfg := &config{addr: *addr, user: *user, password: *password, hostKey: key, bucket: *bucket, maxSize: *maxSize, kills: *kills}
	fmt.Fprintf(os.Stderr, "chaos: seed %d, %d workers for %v\n", *seed, *workers, *duration)

	ctx, cancel := context.WithTimeout(context.Background(), *duration)
	defer cancel()
	st := &stats{}
	ws := make([]*worker, *workers)
	var wg sync.WaitGroup
	for i := range ws {
		ws[i] = &worker{id: i, cfg: cfg, st: st, files: map[string]state{}, rng: rand.New(rand.NewPCG(*seed, uint64(i)))}
		wg.Go(func() { ws[i].run(ctx) })
	}
	// The time is looked at between operations, so a worker ends when the
	// one it is in ends. A server that answers nothing any more would
	// keep it for ever: that is a result too, and not one to wait for.
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(*duration + 2*time.Minute):
		return fmt.Errorf("the workers have not ended two minutes after their time: the server does not answer (seed %d)", *seed)
	}

	// The gateway finishes what the last connections left: an upload that
	// was cut off is aborted after its connection has ended.
	time.Sleep(3 * time.Second)
	objects, uploads, err := check(cfg, *endpoint, ws, st)
	if err != nil {
		return err
	}
	fmt.Printf("operations: %d, of which %d failed; connections cut: %d; logins that did not get through: %d\n",
		st.ops.Load(), st.failed.Load(), st.killed.Load(), st.refusedLogins.Load())
	fmt.Printf("objects checked: %d; multipart uploads left in progress: %d; problems: %d\n", objects, uploads, st.problems.Load())
	if st.problems.Load() > 0 {
		return fmt.Errorf("%d problems, with seed %d", st.problems.Load(), *seed)
	}
	// A server that let nobody in leaves nothing wrong behind either.
	if st.stored.Load() == 0 || objects == 0 {
		return fmt.Errorf("nothing was done: %d uploads were stored and %d objects are left", st.stored.Load(), objects)
	}
	return nil
}

// check asks the storage service what is there, and compares it with what
// the workers know may be there.
func check(cfg *config, endpoint string, ws []*worker, st *stats) (objects, uploads int, err error) {
	ctx := context.Background()
	client := s3.New(s3.Options{
		Region:       "us-east-1",
		BaseEndpoint: &endpoint,
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider(cfg.user, cfg.password, ""),
	})
	// Everything in the bucket, not only where the workers write: an
	// object under a key nobody chose is as wrong as a broken one.
	keys := map[int][]string{}
	all := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{Bucket: &cfg.bucket})
	for all.HasMorePages() {
		page, err := all.NextPage(ctx)
		if err != nil {
			return 0, 0, err
		}
		for _, obj := range page.Contents {
			key := aws.ToString(obj.Key)
			var id int
			var rest string
			if n, _ := fmt.Sscanf(key, "w%d/%s", &id, &rest); n < 1 || id < 0 || id >= len(ws) || !strings.HasPrefix(key, fmt.Sprintf("w%02d/", id)) {
				st.problem("the object %q is not a file of any worker", key)
				continue
			}
			keys[id] = append(keys[id], key)
		}
	}
	for _, w := range ws {
		prefix := fmt.Sprintf("w%02d/", w.id)
		found := map[string]bool{}
		{
			for _, key := range keys[w.id] {
				obj := struct{ Key *string }{&key}
				name := strings.TrimPrefix(key, prefix)
				if name == "" {
					continue // the marker of the directory
				}
				if strings.Contains(name, "/") {
					st.problem("worker %d: the object %q is below its directory, where it writes nothing", w.id, key)
					continue
				}
				found[name] = true
				objects++
				s, known := w.files[name]
				if !known {
					st.problem("worker %d: the object %s was never written", w.id, name)
					continue
				}
				out, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: &cfg.bucket, Key: obj.Key})
				if err != nil {
					return 0, 0, err
				}
				h := sha256.New()
				n, err := io.Copy(h, out.Body)
				out.Body.Close()
				if err != nil {
					return 0, 0, err
				}
				sum, ok := [sha256.Size]byte(h.Sum(nil)), false
				for _, c := range s.may {
					if c.size == n && bytes.Equal(sum[:], sliceOf(c.sum())) {
						ok = true
						break
					}
				}
				if !ok {
					st.problem("worker %d: the object %s has %d bytes that are none of what it may be: %s", w.id, name, n, s)
				}
			}
		}
		for name, s := range w.files {
			if !found[name] && !s.absent {
				st.problem("worker %d: %s is %s, and there is no such object", w.id, name, s)
			}
		}
	}
	out, err := client.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: &cfg.bucket})
	if err != nil {
		return 0, 0, err
	}
	for _, u := range out.Uploads {
		st.problem("a multipart upload of %s is left in progress", aws.ToString(u.Key))
	}
	return objects, len(out.Uploads), nil
}

func sliceOf(a [sha256.Size]byte) []byte { return a[:] }
