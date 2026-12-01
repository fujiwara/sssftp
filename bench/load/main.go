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
		HostKeyAlgorithms: []string{key.Type()},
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

	res := result{Mode: *mode, Connections: *conns, Files: *files, FileBytes: *size, Seconds: elapsed}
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
