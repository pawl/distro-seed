package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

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
