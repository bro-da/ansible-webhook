package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/adnanh/webhook/internal/hook"
	"github.com/ncruces/go-sqlite3/driver"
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
		CREATE TABLE IF NOT EXISTS ansible_queue (
			sequence INTEGER PRIMARY KEY AUTOINCREMENT,
			queue TEXT NOT NULL,
			job_id TEXT NOT NULL UNIQUE,
			secret_env TEXT NOT NULL,
			status TEXT NOT NULL,
			job TEXT NOT NULL,
			run BLOB
		);
		CREATE INDEX IF NOT EXISTS ansible_queue_pending ON ansible_queue (status, queue, sequence);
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
		_, err = db.Exec("PRAGMA secure_delete = ON")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if err == nil {
		_, err = db.Exec(`
			UPDATE ansible_queue
			SET status = 'interrupted', run = NULL,
				job = json_set(job, '$.status', 'interrupted', '$.finished_at', ?)
			WHERE status = 'running'
		`, now)
	}
	if err == nil {
		_, err = db.Exec(`
			UPDATE github_deliveries
			SET job = json_set(job, '$.status', 'interrupted', '$.finished_at', ?)
			WHERE json_extract(job, '$.status') IN ('queued', 'running')
			AND job_id NOT IN (SELECT job_id FROM ansible_queue)
		`, now)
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

func recordGitHubJob(tx *sql.Tx, job ansibleJob, delivery githubDelivery, encoded []byte) (bool, error) {
	result, err := tx.Exec(`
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

type persistedAnsibleRun struct {
	Playbook  string
	Inventory string
	Directory string
	Limit     string
	Timeout   time.Duration
	Options   hook.AnsibleProfileOptions
	Inputs    hookInputs
	SecretEnv []string
}

func enqueueAnsibleJob(db *sql.DB, queue string, job ansibleJob, run persistedAnsibleRun, delivery *githubDelivery) (bool, error) {
	encodedJob, err := json.Marshal(job)
	if err != nil {
		return false, err
	}
	encodedRun, err := json.Marshal(run)
	if err != nil {
		return false, err
	}

	tx, err := db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if delivery != nil {
		inserted, err := recordGitHubJob(tx, job, *delivery, encodedJob)
		if err != nil || !inserted {
			return false, err
		}
	}
	_, err = tx.Exec(`
		INSERT INTO ansible_queue (queue, job_id, secret_env, status, job, run)
		VALUES (?, ?, ?, 'queued', ?, ?)
	`, queue, job.ID, job.secretEnv, string(encodedJob), encodedRun)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func pendingAnsibleQueues(db *sql.DB) ([]string, error) {
	rows, err := db.Query("SELECT DISTINCT queue FROM ansible_queue WHERE status = 'queued'")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var queues []string
	for rows.Next() {
		var queue string
		if err := rows.Scan(&queue); err != nil {
			return nil, err
		}
		queues = append(queues, queue)
	}
	return queues, rows.Err()
}

func claimAnsibleJob(db *sql.DB, queue string) (ansibleJob, persistedAnsibleRun, error) {
	var job ansibleJob
	var run persistedAnsibleRun
	tx, err := db.Begin()
	if err != nil {
		return job, run, err
	}
	defer tx.Rollback()
	var rawJob string
	var rawRun []byte
	err = tx.QueryRow(`
		UPDATE ansible_queue
		SET status = 'running',
			job = json_set(job, '$.status', 'running', '$.started_at', ?)
		WHERE sequence = (
			SELECT sequence FROM ansible_queue WHERE status = 'queued' AND queue = ? ORDER BY sequence LIMIT 1
		)
		RETURNING job, secret_env, run
	`, time.Now().UTC().Format(time.RFC3339Nano), queue).Scan(&rawJob, &job.secretEnv, &rawRun)
	if errors.Is(err, sql.ErrNoRows) {
		return job, run, nil
	}
	if err != nil {
		return job, run, err
	}
	if err := json.Unmarshal([]byte(rawJob), &job); err != nil {
		return job, run, err
	}
	if err := json.Unmarshal(rawRun, &run); err != nil {
		return job, run, err
	}
	return job, run, tx.Commit()
}

func loadAnsibleJob(db *sql.DB, id string) (ansibleJob, error) {
	var job ansibleJob
	var raw string
	err := db.QueryRow("SELECT job, secret_env FROM ansible_queue WHERE job_id = ?", id).Scan(&raw, &job.secretEnv)
	if errors.Is(err, sql.ErrNoRows) {
		return loadGitHubJob(db, id)
	}
	if err != nil {
		return job, err
	}
	err = json.Unmarshal([]byte(raw), &job)
	return job, err
}

func finishAnsibleJob(db *sql.DB, job ansibleJob) error {
	encoded, err := json.Marshal(job)
	if err != nil {
		return err
	}
	_, err = db.Exec("UPDATE ansible_queue SET status = ?, job = ?, run = NULL WHERE job_id = ?",
		job.Status, string(encoded), job.ID)
	return err
}
