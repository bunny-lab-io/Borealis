//go:build borealis_c2 && borealis_initial_db

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"syscall"

	"borealis/api-backend/internal/clusterbootstrap"
)

// This private site-worker executable has only one entry. In particular,
// never load the API configuration, start a listener or expose a SQL error.
func main() {
	os.Exit(runProjectedInitializer())
}

func runProjectedInitializer() (status int) {
	defer func() {
		if recover() != nil {
			status = 1
		}
	}()
	if len(os.Args) != 2 || os.Geteuid() == 0 {
		return int(initialDBRequest)
	}
	q, err := decodeInitialSQLRequest(os.Args[1])
	if err != nil {
		return int(initialDBRequest)
	}
	raw := os.Getenv("BOREALIS_DATABASE_URL")
	// lib/pq also consumes environment settings. No inherited PG*, home
	// directory service files or arbitrary runtime flags belong to this job.
	os.Clearenv()
	dsn, err := initialSQLRouteURL(raw)
	if err != nil {
		return int(initialDBConnect)
	}
	log, err := os.OpenFile("/dev/termination-log", os.O_WRONLY|syscall.O_NOFOLLOW|os.O_TRUNC, 0)
	if err != nil {
		return int(initialDBPublication)
	}
	defer log.Close()
	stat, err := log.Stat()
	if err != nil || !stat.Mode().IsRegular() {
		return int(initialDBPublication)
	}
	db := sql.OpenDB(&postgresControlConnector{dsn: dsn})
	db.SetMaxOpenConns(1)
	defer db.Close()
	r, err := q.run(context.Background(), db)
	if err != nil {
		if rejection, ok := err.(initialSQLRejection); ok {
			return int(rejection)
		}
		if errors.Is(err, clusterbootstrap.ErrMutationUnknown) {
			return int(initialDBUnknownCommit)
		}
		return 1
	}
	b, err := json.Marshal(r)
	if err != nil {
		return int(initialDBPublication)
	}
	if _, err = decodeInitialSQLReply(b, q); err != nil {
		return int(initialDBPublication)
	}
	n, err := log.Write(b)
	if err != nil || n != len(b) || log.Sync() != nil {
		return int(initialDBPublication)
	}
	return 0
}
