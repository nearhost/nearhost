package testutil

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// HostKeyServer is an SSH server on a loopback port that shows its host keys
// and lets nobody in. It stops when the test ends.
type HostKeyServer struct {
	Addr string
	Port int
	Keys []ssh.Signer
}

// StartHostKeyServer starts an SSH server showing an Ed25519 key, and an
// ECDSA key when withECDSA is set.
func StartHostKeyServer(t *testing.T, withECDSA bool) *HostKeyServer {
	t.Helper()
	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ed, err := ssh.NewSignerFromKey(edPriv)
	if err != nil {
		t.Fatal(err)
	}
	srv := &HostKeyServer{Keys: []ssh.Signer{ed}}
	if withECDSA {
		ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		ec, err := ssh.NewSignerFromKey(ecPriv)
		if err != nil {
			t.Fatal(err)
		}
		srv.Keys = append(srv.Keys, ec)
	}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) {
			return nil, errors.New("no")
		},
	}
	for _, k := range srv.Keys {
		cfg.AddHostKey(k)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(10 * time.Second))
				ssh.NewServerConn(conn, cfg)
			}()
		}
	}()
	srv.Addr = ln.Addr().String()
	srv.Port = ln.Addr().(*net.TCPAddr).Port
	return srv
}

// SilentListener accepts TCP connections and never says a word.
func SilentListener(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var held []net.Conn
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range held {
			c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c)
			mu.Unlock()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}
