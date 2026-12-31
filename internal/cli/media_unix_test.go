//go:build unix

package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"

	"github.com/nearhost/nearhost/internal/agentapi"
	"github.com/nearhost/nearhost/internal/documents"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
)

// pipeEnds is a reader and a writer as one connection.
type pipeEnds struct {
	io.Reader
	io.WriteCloser
}

// sftpServer is either of pkg/sftp's servers.
type sftpServer interface {
	Serve() error
	Close() error
}

// overSFTP has every server of s read through a real SFTP client from the
// server that serve makes, and returns the client. Once wait is set, each
// message takes that long, one way.
func overSFTP(t *testing.T, s *shower, wait *atomic.Int64, serve func(io.ReadWriteCloser) (sftpServer, error)) *sftp.Client {
	t.Helper()
	serverReader, clientWriter := testutil.NewDelayPipe(wait)
	clientReader, serverWriter := testutil.NewDelayPipe(wait)
	server, err := serve(pipeEnds{serverReader, serverWriter})
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = server.Serve()
	}()
	client, err := sftp.NewClientPipe(clientReader, clientWriter)
	if err != nil {
		t.Fatal(err)
	}
	onServer(t, s, documents.SFTPFS(client))
	t.Cleanup(func() {
		server.Close()
		client.Close()
		<-served
	})
	return client
}

// A file on a server that can't be read is a problem of the request, before
// the user is asked about it.
func TestResolveMediaUnreadableOverSFTP(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs a file this user can't read")
	}
	s := localShower(t)
	overSFTP(t, s, new(atomic.Int64), func(conn io.ReadWriteCloser) (sftpServer, error) { return sftp.NewServer(conn) })
	dir := realDir(t, t.TempDir())
	good, bad := filepath.Join(dir, "a.png"), filepath.Join(dir, "b.png")
	writeFile(t, good, "x")
	writeFile(t, bad, "x")
	if err := os.Chmod(bad, 0); err != nil {
		t.Fatal(err)
	}
	if files, err := s.ResolveMedia(context.Background(), "mini", askedPaths(good)); err != nil || len(files) != 1 {
		t.Fatalf("a readable one: %v, %v", files, err)
	}
	_, err := s.ResolveMedia(context.Background(), "mini", askedPaths(good, bad))
	want := agentapi.MediaProblem{Path: bad, Code: report.AgentNotMedia, Why: "Nearhost isn't allowed to read b.png."}
	if got := mediaProblems(t, err); len(got) != 1 || got[0] != want {
		t.Fatalf("problems %+v, want %+v", got, want)
	}
}

// The most files a request shows are found and opened on a server 50 ms away
// in about a second and a half. One after another they would take about 17 s,
// so the limit leaves room for a loaded machine.
func TestResolveMediaSpeedOverSFTP(t *testing.T) {
	s := localShower(t)
	// The files are in memory: in the temporary folder, what other tests write
	// changes a folder on the way, and each file is then checked again.
	var wait atomic.Int64
	client := overSFTP(t, s, &wait, func(conn io.ReadWriteCloser) (sftpServer, error) {
		return sftp.NewRequestServer(conn, sftp.InMemHandler()), nil
	})
	if err := client.MkdirAll("/srv/shots"); err != nil {
		t.Fatal(err)
	}
	var paths []string
	for i := range 50 {
		p := fmt.Sprintf("/srv/shots/%02d.png", i)
		f, err := client.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		paths = append(paths, p)
	}
	wait.Store(int64(25 * time.Millisecond))
	started := time.Now()
	if _, err := s.ResolveMedia(context.Background(), "mini", askedPaths(paths...)); err != nil {
		t.Fatal(err)
	}
	took := time.Since(started)
	t.Logf("50 files at a 50 ms round trip took %v", took)
	if took > 8*time.Second {
		t.Errorf("took %v, want about 1.5s", took)
	}
}
