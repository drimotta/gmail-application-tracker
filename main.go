// Command application-tracker starts the single-user job application tracker
// HTTP server over either a Unix domain socket (SOCKET_PATH) or TCP port (PORT).
package main

import (
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"

	"application-tracker/internal/db"
	"application-tracker/internal/gmailutil"
	"application-tracker/internal/server"
)

func main() {
	seedFlag := flag.String("seed", "", "Optional path to a JSON seed file loaded when database tables are empty (overrides SEED_FILE)")
	flag.Parse()

	port := envOrDefault("PORT", "8080")
	socketPath := os.Getenv("SOCKET_PATH")
	dbPath := envOrDefault("DB_PATH", "./data/applications.db")
	seedFile := *seedFlag
	if seedFile == "" {
		seedFile = os.Getenv("SEED_FILE")
	}
	authUser := envOrDefault("APP_AUTH_USER", "admin")
	authPass := envOrDefault("APP_AUTH_PASS", "changeme")
	if authPass == "changeme" {
		log.Printf("warning: using default APP_AUTH_PASS; set APP_AUTH_USER and APP_AUTH_PASS in production")
	}

	conn, err := db.Open(dbPath)
	if err != nil {
		log.Fatalf("failed to open database: %v", err)
	}
	defer conn.Close()

	if err := db.SeedFromJSONIfEmpty(conn, seedFile); err != nil {
		log.Fatalf("failed to seed database from %s: %v", seedFile, err)
	}

	if removed, err := db.RepairAndDeduplicate(conn, gmailutil.IdentityFromEnv()); err != nil {
		log.Printf("warning: startup deduplication failed: %v", err)
	} else if removed > 0 {
		log.Printf("repaired and deduplicated %d duplicate/malformed rows", removed)
	}

	srv := server.New(conn)
	handler := server.BasicAuthMiddleware(authUser, authPass, srv.Handler())

	if socketPath != "" {
		_ = os.MkdirAll(filepath.Dir(socketPath), 0o755)
		_ = os.Remove(socketPath)
		ln, err := net.Listen("unix", socketPath)
		if err != nil {
			log.Fatalf("failed to listen on unix socket %s: %v", socketPath, err)
		}
		// Allow reverse proxy workers (e.g. nginx www-data) to connect to the socket.
		if err := os.Chmod(socketPath, 0o666); err != nil {
			log.Fatalf("failed to chmod unix socket %s: %v", socketPath, err)
		}
		log.Printf("application-tracker listening on unix:%s (db=%s)", socketPath, dbPath)
		if err := http.Serve(ln, handler); err != nil {
			log.Fatalf("server error: %v", err)
		}
		return
	}

	addr := ":" + port
	log.Printf("application-tracker listening on %s (db=%s)", addr, dbPath)
	if err := http.ListenAndServe(addr, handler); err != nil {
		log.Fatalf("server error: %v", err)
	}
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
