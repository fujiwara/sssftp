// Command load runs many SFTP transfers at once against a gateway and
// reports how long they took. See bench/README.md.
//
// Each connection uploads one file of the given size, downloads the one an
// earlier upload left, or just stays connected. The data is pseudo-random and made on the fly,
// so the load program itself needs little memory and no disk.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

type result struct {
	Mode        string  `json:"mode"`
	Connections int     `json:"connections"`
	Files       int     `json:"files"`
	FileBytes   int64   `json:"file_bytes"`
	Seconds     float64 `json:"seconds"`
	MiBPerSec   float64 `json:"mib_per_second"`
	FilesPerSec float64 `json:"files_per_second"`
	Failed      int     `json:"failed"`
	// ServerCPUSeconds is the processor time the server used while the
	// transfers ran, if -server-pid names it.
	ServerCPUSeconds float64 `json:"server_cpu_seconds"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	var (
		addr     = flag.String("addr", "127.0.0.1:2222", "address of the gateway")
		user     = flag.String("user", "", "user name (the access key ID)")
		password = flag.String("password", "", "password (the secret access key)")
		hostKey  = flag.String("host-key", "", "file with the public host key of the gateway, in authorized_keys format")
		dir      = flag.String("dir", "", "remote directory for the files, such as /bucket/load")
		conns    = flag.Int("connections", 1, "connections, each transferring its files one after another")
		files    = flag.Int("files", 1, "files each connection transfers")
		reconn   = flag.Bool("reconnect", false, "log in anew for every file, and disconnect after it")
		size     = flag.Int64("size", 64<<20, "size of each file in bytes")
		mode     = flag.String("mode", "upload", "upload, download, or idle: connect, start an SFTP session, and do nothing")
		hold     = flag.Duration("hold", 5*time.Second, "how long the connections are kept in idle mode")
		srvPID   = flag.Int("server-pid", 0, "process ID of the server, to report the processor time it uses while the transfers run (Linux)")
		clkTck   = flag.Float64("clk-tck", 100, "clock ticks per second of the system, as getconf CLK_TCK prints it")
	)
	flag.Parse()
	if *mode != "upload" && *mode != "download" && *mode != "idle" {
		return fmt.Errorf("invalid -mode %q", *mode)
	}
	keyLine, err := os.ReadFile(*hostKey)
	if err != nil {
		return err
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey(keyLine)
	if err != nil {
		return fmt.Errorf("host key: %w", err)
	}
	cfg := &ssh.ClientConfig{
		User:            *user,
		Auth:            []ssh.AuthMethod{ssh.Password(*password)},
		HostKeyCallback: ssh.FixedHostKey(key),
		// a server with several host keys must offer the one that is given
		HostKeyAlgorithms: hostKeyAlgorithms(key),
		Timeout:           30 * time.Second,
	}

	// dial logs in and starts an SFTP session. The function it returns
	// ends both.
	dial := func() (*sftp.Client, func(), error) {
		conn, err := ssh.Dial("tcp", *addr, cfg)
		if err != nil {
			return nil, nil, err
		}
		// writes in flight at once, as OpenSSH sends them
		c, err := sftp.NewClient(conn, sftp.UseConcurrentWrites(true))
		if err != nil {
			conn.Close()
			return nil, nil, err
		}
		return c, func() { c.Close(); conn.Close() }, nil
	}

	// Connect first, so that what is timed is the transfers. With
	// -reconnect the logins are part of what is timed.
	clients := make([]*sftp.Client, *conns)
	if !*reconn || *mode == "idle" {
		for i := range clients {
			c, closeConn, err := dial()
			if err != nil {
				return fmt.Errorf("connection %d: %w", i, err)
			}
			defer closeConn()
			clients[i] = c
		}
	}

	if *mode == "idle" {
		// One request each, so that every session is fully set up, and
		// then nothing.
		for i, c := range clients {
			if _, err := c.Getwd(); err != nil {
				return fmt.Errorf("connection %d: %w", i, err)
			}
		}
		time.Sleep(*hold)
		return json.NewEncoder(os.Stdout).Encode(result{Mode: *mode, Connections: *conns, Seconds: hold.Seconds()})
	}

	// What the server spends from here on is spent on the transfers: the
	// connections are logged in, unless -reconnect makes logins part of it.
	cpu0, err := cpuSeconds(*srvPID, *clkTck)
	if err != nil {
		return err
	}
	start := time.Now()
	errs := make([]error, *conns)
	var wg sync.WaitGroup
	for i, c := range clients {
		wg.Go(func() {
			for n := range *files {
				path := fmt.Sprintf("%s/file-%04d-%05d.bin", *dir, i, n)
				c, closeConn := c, func() {}
				var err error
				if *reconn {
					c, closeConn, err = dial()
				}
				if err == nil {
					if *mode == "upload" {
						err = upload(c, path, *size, uint64(i*(*files)+n))
					} else {
						err = download(c, path, *size)
					}
					closeConn()
				}
				if err != nil {
					errs[i] = fmt.Errorf("file %d: %w", n, err)
					return
				}
			}
		})
	}
	wg.Wait()
	elapsed := time.Since(start).Seconds()
	cpu1, err := cpuSeconds(*srvPID, *clkTck)
	if err != nil {
		return err
	}

	res := result{Mode: *mode, Connections: *conns, Files: *files, FileBytes: *size, Seconds: elapsed, ServerCPUSeconds: cpu1 - cpu0}
	for i, err := range errs {
		if err != nil {
			res.Failed++
			fmt.Fprintf(os.Stderr, "connection %d: %v\n", i, err)
		}
	}
	// a connection that failed is counted as having transferred nothing
	done := float64(*conns-res.Failed) * float64(*files)
	res.MiBPerSec = float64(*size) * done / (1 << 20) / elapsed
	res.FilesPerSec = done / elapsed
	if err := json.NewEncoder(os.Stdout).Encode(res); err != nil {
		return err
	}
	if res.Failed > 0 {
		return fmt.Errorf("%d of %d transfers failed", res.Failed, *conns)
	}
	return nil
}

// hostKeyAlgorithms returns the algorithms a server may prove the given
// host key with. A server with several host keys must offer this one, and
// an RSA key is not signed for with SHA-1, which its type name stands for.
func hostKeyAlgorithms(key ssh.PublicKey) []string {
	switch key.Type() {
	case ssh.KeyAlgoRSA:
		return []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512}
	case ssh.CertAlgoRSAv01:
		return []string{ssh.CertAlgoRSASHA256v01, ssh.CertAlgoRSASHA512v01}
	}
	return []string{key.Type()}
}

// cpuSeconds returns the processor time the process has used so far, in
// user and system mode, from /proc. It is zero for no process.
func cpuSeconds(pid int, clkTck float64) (float64, error) {
	if pid == 0 {
		return 0, nil
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	// The fields after the command, which is in parentheses and may have
	// spaces: the state is the first, utime and stime the 12th and 13th.
	_, rest, ok := strings.Cut(string(b), ") ")
	fields := strings.Fields(rest)
	if !ok || len(fields) < 13 {
		return 0, fmt.Errorf("unexpected /proc/%d/stat", pid)
	}
	utime, err1 := strconv.ParseFloat(fields[11], 64)
	stime, err2 := strconv.ParseFloat(fields[12], 64)
	if err := errors.Join(err1, err2); err != nil {
		return 0, fmt.Errorf("/proc/%d/stat: %w", pid, err)
	}
	return (utime + stime) / clkTck, nil
}

func upload(c *sftp.Client, path string, size int64, seed uint64) error {
	f, err := c.Create(path)
	if err != nil {
		return err
	}
	// ReadFrom needs the size to send writes concurrently.
	src := &sizedReader{r: io.LimitReader(rand.NewChaCha8([32]byte{byte(seed), byte(seed >> 8)}), size), n: size}
	if _, err := f.ReadFrom(src); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func download(c *sftp.Client, path string, size int64) error {
	f, err := c.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	n, err := f.WriteTo(io.Discard)
	if err != nil {
		return err
	}
	if n != size {
		return fmt.Errorf("read %d bytes, want %d", n, size)
	}
	return nil
}

// sizedReader is a reader of a known length, which the SFTP client asks for
// through Len.
type sizedReader struct {
	r io.Reader
	n int64
}

func (s *sizedReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	s.n -= int64(n)
	if s.n < 0 {
		return n, errors.New("read past the announced size")
	}
	return n, err
}

func (s *sizedReader) Len() int { return int(s.n) }
