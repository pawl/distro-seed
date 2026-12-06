package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
)

const (
	statusInterval   = 30 * time.Second // Frequency of status logging
	announceInterval = 10 * time.Minute // Re-announce to trackers/DHT
)

func main() {
	// Disable the default timestamp in log package to avoid duplicate dates
	log.SetFlags(0)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	setupSignalHandling(cancel)

	downloadDir := flag.String("dir", getEnv("DOWNLOAD_DIR", "./downloads"), "Directory to store downloaded files")
	torrentURLs := flag.String("url", getEnv("TORRENT_URLS", ""), "Comma-separated list of torrent URLs or magnet links")
	listenPort := flag.Int("port", 6881, "TCP and UDP port to accept peer connections on")
	flag.Parse()

	// Set the path for seedStatsFile dynamically based on downloadDir
	seedStatsFile := filepath.Join(*downloadDir, "seed_stats.txt")

	if *torrentURLs == "" {
		log.Fatal("❌ No torrent URLs or magnet links provided. Set -url flag or TORRENT_URLS environment variable.")
	}

	torrentList := parseTorrentURLs(*torrentURLs)
	ensureDirectoryExists(*downloadDir)

	client := configureTorrentClient(*downloadDir, *listenPort)
	defer client.Close()

	// Initialize the grand total uploaded amount from the stats file
	totalUploaded := readTotalUploaded(seedStatsFile)

	// Periodic tasks
	go logPeriodicTorrentStatus(ctx, client, seedStatsFile, &totalUploaded)
	go periodicAnnounce(ctx, client)

	processTorrents(ctx, client, torrentList, *downloadDir)

	<-ctx.Done()
	log.Println("🛑 Shutting down torrent client...")
}

func getEnv(key, fallback string) string {
	if value, exists := os.LookupEnv(key); exists {
		return value
	}
	return fallback
}

func parseTorrentURLs(input string) []string {
	urls := strings.Split(input, ",")
	for i, url := range urls {
		urls[i] = strings.TrimSpace(url)
	}
	return urls
}

func ensureDirectoryExists(path string) {
	if err := os.MkdirAll(path, 0755); err != nil {
		log.Fatalf("❌ Failed to create directory '%s': %v", path, err)
	}
}

func configureTorrentClient(downloadDir string, listenPort int) *torrent.Client {
	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = downloadDir
	cfg.ListenPort = listenPort
	cfg.Seed = true
	cfg.NoUpload = false // Allow uploading

	// **Increase Connection Limits**
	cfg.EstablishedConnsPerTorrent = 100 // Allow more concurrent connections
	cfg.HalfOpenConnsPerTorrent = 50     // Allow more incoming connections

	// **Enable Peer Discovery**
	cfg.NoDHT = false      // Enable DHT for decentralized peer discovery
	cfg.DisablePEX = false // Enable Peer Exchange (PEX)

	client, err := torrent.NewClient(cfg)
	if err != nil {
		log.Fatalf("❌ Failed to create torrent client: %v", err)
	}
	return client
}

func processTorrents(ctx context.Context, client *torrent.Client, urls []string, downloadDir string) {
	for _, url := range urls {
		if strings.HasPrefix(url, "magnet:?") {
			// Handle magnet URLs
			log.Printf("📥 Adding magnet URL: %s", url)
			t, err := client.AddMagnet(url)
			if err != nil {
				log.Printf("⚠️ Error adding magnet URL '%s': %v", url, err)
				continue
			}
			go waitForMagnetMetadata(ctx, t)
		} else {
			// Handle regular torrent file URLs
			if t, err := addTorrent(client, url, downloadDir); err != nil {
				log.Printf("⚠️ Error adding torrent from URL '%s': %v", url, err)
			} else {
				go seedTorrent(ctx, t)
			}
		}
	}
}

func waitForMagnetMetadata(ctx context.Context, t *torrent.Torrent) {
	log.Printf("⏳ Waiting for metadata: %s", t.InfoHash().HexString())
	<-t.GotInfo() // Wait for metadata
	log.Printf("✅ Metadata retrieved: %s", t.Name())
	go seedTorrent(ctx, t)
}

var httpClient = &http.Client{Timeout: time.Minute}

func addTorrent(client *torrent.Client, url, downloadDir string) (*torrent.Torrent, error) {
	torrentPath := filepath.Join(downloadDir, filepath.Base(url))

	meta, err := loadTorrentFile(torrentPath)
	if err != nil {
		log.Printf("📥 Downloading torrent file: %s", url)
		if meta, err = downloadTorrentFile(url, torrentPath); err != nil {
			return nil, err
		}
		log.Printf("✅ Torrent file saved: %s", torrentPath)
	}

	t, err := client.AddTorrent(meta)
	if err != nil {
		return nil, fmt.Errorf("❌ Failed to add torrent: %w", err)
	}

	return t, nil
}

// loadTorrentFile also decodes the info dict, since LoadFromFile accepts
// any bencode, such as a tracker-style error reply.
func loadTorrentFile(path string) (*metainfo.MetaInfo, error) {
	meta, err := metainfo.LoadFromFile(path)
	if err != nil {
		return nil, err
	}
	if _, err := meta.UnmarshalInfo(); err != nil {
		return nil, err
	}
	return meta, nil
}

// downloadTorrentFile only writes dest once the body parses as a torrent,
// because addTorrent reuses whatever file is at dest on every later start.
func downloadTorrentFile(url, dest string) (*metainfo.MetaInfo, error) {
	resp, err := httpClient.Get(url)
	if err != nil {
		return nil, fmt.Errorf("❌ Failed to download torrent: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("❌ Failed to download torrent: %s", resp.Status)
	}

	tmp, err := os.CreateTemp(filepath.Dir(dest), ".download-*.torrent")
	if err != nil {
		return nil, fmt.Errorf("❌ Failed to create torrent file: %w", err)
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.ReadFrom(resp.Body)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, fmt.Errorf("❌ Failed to save torrent file: %w", err)
	}

	meta, err := loadTorrentFile(tmp.Name())
	if err != nil {
		return nil, fmt.Errorf("❌ Downloaded file is not a valid torrent: %w", err)
	}
	if err := os.Rename(tmp.Name(), dest); err != nil {
		return nil, fmt.Errorf("❌ Failed to save torrent file: %w", err)
	}
	return meta, nil
}

func seedTorrent(ctx context.Context, t *torrent.Torrent) {
	<-t.GotInfo()   // Wait for metadata before proceeding
	t.DownloadAll() // Ensure we have the entire file before seeding
	log.Printf("🌱 Seeding: %s (Size: %d MB)", t.Name(), t.Length()/1024/1024)

	// Keep running until termination signal
	<-ctx.Done()
}

func readTotalUploaded(seedStatsFile string) int64 {
	file, err := os.Open(seedStatsFile)
	if err != nil {
		log.Printf("Warning: Could not open seed stats file for reading: %v", err)
		return 0
	}
	defer file.Close()

	var totalUploaded int64
	_, err = fmt.Fscanf(file, "%d", &totalUploaded)
	if err != nil {
		log.Printf("Warning: Failed to read total uploaded from file: %v", err)
		return 0
	}

	return totalUploaded
}

func logPeriodicTorrentStatus(ctx context.Context, client *torrent.Client, seedStatsFile string, totalUploaded *int64) {
	ticker := time.NewTicker(statusInterval)
	defer ticker.Stop()

	// Track the previously recorded total uploaded for each torrent
	previousUploads := make(map[string]int64)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			logCurrentTorrentStatus(client, seedStatsFile, totalUploaded, previousUploads)
		}
	}
}

func logCurrentTorrentStatus(client *torrent.Client, seedStatsFile string, totalUploaded *int64, previousUploads map[string]int64) {
	var sessionUpload int64

	for _, t := range client.Torrents() {
		stats := t.Stats()
		uploaded := stats.ConnStats.BytesWrittenData.Int64()

		// Get the previously recorded upload for this torrent
		prevUploaded := previousUploads[t.InfoHash().HexString()]

		// Calculate the total uploaded for this session
		increment := uploaded - prevUploaded

		// Update the map with the latest upload value for this torrent
		previousUploads[t.InfoHash().HexString()] = uploaded

		// Add the increment to the session's total upload
		sessionUpload += increment

		// Log per-torrent stats (total uploaded since program started)
		log.Printf("➡️ %s - %d peers - Total Uploaded: %.2f MB",
			t.Name(), len(t.PeerConns()), float64(uploaded)/1024/1024)
	}

	// Update the grand total uploaded with the session's upload
	*totalUploaded += sessionUpload

	log.Printf("📊 Total uploaded: %.2f MB (all runs)", float64(*totalUploaded)/1024/1024)

	// Write the updated total uploaded to the stats file
	file, err := os.Create(seedStatsFile)
	if err != nil {
		log.Printf("Error: Could not open seed stats file for writing: %v", err)
		return
	}
	defer file.Close()

	_, err = fmt.Fprintf(file, "%d", *totalUploaded)
	if err != nil {
		log.Printf("Error: Failed to write total uploaded to file: %v", err)
	}
}

// Periodically re-announce to DHT and trackers
func periodicAnnounce(ctx context.Context, client *torrent.Client) {
	ticker := time.NewTicker(15 * time.Minute) // Announce every 15 minutes
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			log.Println("🔄 Re-announcing torrents to trackers and DHT...")

			for _, t := range client.Torrents() {
				if t.Stats().TotalPeers < 10 { // Only re-announce if we have few peers
					log.Printf("🔄 Re-announcing: %s", t.Name())

					// Re-announce to all trackers
					for _, tracker := range t.Metainfo().AnnounceList {
						t.ModifyTrackers([][]string{tracker})
					}

					// Re-announce to DHT
					var infoHash [20]byte
					copy(infoHash[:], t.InfoHash().Bytes())
					for _, dhtServer := range client.DhtServers() {
						dhtServer.Announce(infoHash, client.LocalPort(), true)
					}
				}
			}
		}
	}
}

// Handle SIGINT and SIGTERM for graceful shutdown
func setupSignalHandling(cancelFunc context.CancelFunc) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-signals
		log.Println("🛑 Received shutdown signal...")
		cancelFunc()
	}()
}
