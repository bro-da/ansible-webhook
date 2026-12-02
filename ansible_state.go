package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/ncruces/go-sqlite3/driver"
	_ "github.com/ncruces/go-sqlite3/embed"
)

var errDeliveryConflict = errors.New("GitHub delivery ID has a different signed body")

func openAnsibleState(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(abs, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	db, err := driver.Open(abs)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS github_deliveries (
			hook TEXT NOT NULL,
			delivery_id TEXT NOT NULL,
			body_sha256 BLOB NOT NULL,
			job_id TEXT NOT NULL UNIQUE,
			secret_env TEXT NOT NULL,
			job TEXT NOT NULL,
			PRIMARY KEY (hook, delivery_id),
			UNIQUE (hook, body_sha256)
		);
	`)
	if err == nil {
		_, err = db.Exec(`
			UPDATE github_deliveries
			SET job = json_set(job, '$.status', 'interrupted', '$.finished_at', ?)
			WHERE json_extract(job, '$.status') IN ('queued', 'running')
		`, time.Now().UTC().Format(time.RFC3339Nano))
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func findGitHubJob(db *sql.DB, hookID string, delivery githubDelivery) (string, error) {
	var id, deliveryID string
	var body []byte
	err := db.QueryRow(`
		SELECT job_id, delivery_id, body_sha256 FROM github_deliveries
		WHERE hook = ? AND (delivery_id = ? OR body_sha256 = ?)
		ORDER BY delivery_id = ? DESC LIMIT 1
	`, hookID, delivery.id, delivery.body[:], delivery.id).Scan(&id, &deliveryID, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if deliveryID == delivery.id && !bytes.Equal(body, delivery.body[:]) {
		return "", errDeliveryConflict
	}
	return id, nil
}

func recordGitHubJob(db *sql.DB, job ansibleJob, delivery githubDelivery) (bool, error) {
	encoded, err := json.Marshal(job)
	if err != nil {
		return false, err
	}
	result, err := db.Exec(`
		INSERT INTO github_deliveries (hook, delivery_id, body_sha256, job_id, secret_env, job)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING
	`, job.Hook, delivery.id, delivery.body[:], job.ID, job.secretEnv, string(encoded))
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func loadGitHubJob(db *sql.DB, id string) (ansibleJob, error) {
	var raw string
	var job ansibleJob
	err := db.QueryRow("SELECT job, secret_env FROM github_deliveries WHERE job_id = ?", id).Scan(&raw, &job.secretEnv)
	if errors.Is(err, sql.ErrNoRows) {
		return job, nil
	}
	if err != nil {
		return job, err
	}
	err = json.Unmarshal([]byte(raw), &job)
	return job, err
}

func saveGitHubJob(db *sql.DB, job ansibleJob) error {
	encoded, err := json.Marshal(job)
	if err != nil {
		return err
	}
	_, err = db.Exec("UPDATE github_deliveries SET job = ? WHERE job_id = ?", string(encoded), job.ID)
	return err
}
