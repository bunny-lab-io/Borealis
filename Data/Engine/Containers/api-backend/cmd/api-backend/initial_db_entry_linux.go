//go:build borealis_c2 && borealis_initial_db

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"syscall"
)

// This private site-worker executable has only one entry. In particular,
// never load the API configuration, start a listener or expose a SQL error.
func main() {
	if !runProjectedInitializer() {
		os.Exit(1)
	}
}
func runProjectedInitializer() (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	if len(os.Args) != 2 || os.Geteuid() == 0 {
		return false
	}
	q, err := decodeInitialSQLRequest(os.Args[1])
	if err != nil {
		return false
	}
	raw := os.Getenv("BOREALIS_DATABASE_URL")
	// lib/pq also consumes environment settings. No inherited PG*, home
	// directory service files or arbitrary runtime flags belong to this job.
	os.Clearenv()
	dsn, err := initialSQLRouteURL(raw)
	if err != nil {
		return false
	}
	log, err := os.OpenFile("/dev/termination-log", os.O_WRONLY|syscall.O_NOFOLLOW|os.O_TRUNC, 0)
	if err != nil {
		return false
	}
	defer log.Close()
	stat, err := log.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		return false
	}
	db := sql.OpenDB(&postgresControlConnector{dsn: dsn})
	db.SetMaxOpenConns(1)
	defer db.Close()
	r, err := q.run(context.Background(), db)
	if err != nil {
		return false
	}
	b, err := json.Marshal(r)
	if err != nil {
		return false
	}
	if _, err = decodeInitialSQLReply(b, q); err != nil {
		return false
	}
	n, err := log.Write(b)
	return err == nil && n == len(b) && log.Sync() == nil
}
