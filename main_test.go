package main

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

func validTorrent(t *testing.T) []byte {
	info := metainfo.Info{Name: "test.iso", PieceLength: 16384, Length: 1, Pieces: make([]byte, 20)}
	mi := metainfo.MetaInfo{InfoBytes: bencode.MustMarshal(info)}
	var buf bytes.Buffer
	if err := mi.Write(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDownloadTorrentFile(t *testing.T) {
	good := validTorrent(t)
	tests := []struct {
		name   string
		status int
		body   []byte
		wantOK bool
	}{
		{"valid torrent", http.StatusOK, good, true},
		{"404 page", http.StatusNotFound, []byte("<html>Not Found</html>"), false},
		{"200 with HTML", http.StatusOK, []byte("<html>mirror maintenance</html>"), false},
		{"bencode without info", http.StatusOK, []byte("d14:failure reason9:not founde"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				w.Write(tc.body)
			}))
			defer srv.Close()
			dir := t.TempDir()
			dest := filepath.Join(dir, "x.torrent")

			_, err := downloadTorrentFile(srv.URL+"/x.torrent", dest)

			if (err == nil) != tc.wantOK {
				t.Fatalf("err = %v, want ok = %v", err, tc.wantOK)
			}
			_, statErr := os.Stat(dest)
			if exists := statErr == nil; exists != tc.wantOK {
				t.Errorf("dest exists = %v, want %v", exists, tc.wantOK)
			}
			if leftovers, _ := filepath.Glob(filepath.Join(dir, ".download-*")); len(leftovers) > 0 {
				t.Errorf("temp files left behind: %v", leftovers)
			}
		})
	}
}

func newTestClient(t *testing.T, dataDir string) *torrent.Client {
	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = dataDir
	cfg.ListenPort = 0
	cfg.NoDHT = true
	cfg.DisableTrackers = true
	cfg.NoDefaultPortForwarding = true
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cl.Close() })
	return cl
}

func torrentOf(t *testing.T, path string) *metainfo.MetaInfo {
	info := metainfo.Info{PieceLength: 16384}
	if err := info.BuildFromFilePath(path); err != nil {
		t.Fatal(err)
	}
	return &metainfo.MetaInfo{InfoBytes: bencode.MustMarshal(info)}
}

func seedLog(t *testing.T, cl *torrent.Client, mi *metainfo.MetaInfo, wait time.Duration) string {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	tor, err := cl.AddTorrent(mi)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	seedTorrent(ctx, tor)
	return buf.String()
}

func TestSeedingIsLoggedOnceTheDataIsComplete(t *testing.T) {
	dir := t.TempDir()
	iso := filepath.Join(dir, "test.iso")
	if err := os.WriteFile(iso, bytes.Repeat([]byte("x"), 40000), 0o644); err != nil {
		t.Fatal(err)
	}
	out := seedLog(t, newTestClient(t, dir), torrentOf(t, iso), 10*time.Second)
	if !strings.Contains(out, "Seeding: test.iso") {
		t.Errorf("log = %q, want a Seeding line", out)
	}
}

// Logging "Seeding" straight after DownloadAll reported a torrent with no
// data as seeding.
func TestSeedingIsNotLoggedWhileDataIsMissing(t *testing.T) {
	src := t.TempDir()
	iso := filepath.Join(src, "test.iso")
	if err := os.WriteFile(iso, bytes.Repeat([]byte("x"), 40000), 0o644); err != nil {
		t.Fatal(err)
	}
	out := seedLog(t, newTestClient(t, t.TempDir()), torrentOf(t, iso), 500*time.Millisecond)
	if strings.Contains(out, "Seeding") {
		t.Errorf("log = %q, want no Seeding line before the data is complete", out)
	}
}
