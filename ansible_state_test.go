package main

import (
	"crypto/sha256"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/adnanh/webhook/internal/hook"
)

func TestGitHubDeliveryDeduplication(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delivery state.sqlite")
	db, err := openAnsibleState(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { db.Close() }()

	const queueName = "staging"
	h := &hook.Hook{ID: "deploy-staging", AnsibleJobs: &hook.AnsibleJobs{}}
	selection := ansibleSelection{targetAlias: queueName, target: hook.AnsibleTarget{
		Queue: queueName, SecretEnv: "STAGING_TOKEN",
	}}
	q := ansibleJobQueue{
		db:             db,
		durableWorkers: map[string]bool{queueName: true}, // Keep the worker paused.
	}
	original := githubDelivery{"original", sha256.Sum256([]byte("signed push"))}
	replay := githubDelivery{"another-id", original.body}
	conflict := githubDelivery{original.id, sha256.Sum256([]byte("another signed push"))}

	type submission struct {
		job       ansibleJob
		duplicate bool
		err       error
	}
	var results [8]submission
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() {
			results[i].job, results[i].duplicate, results[i].err = q.submit(h, &hook.Request{}, selection, &original)
		})
	}
	wg.Wait()
	id := results[0].job.ID
	newJobs := 0
	for _, result := range results {
		if result.err != nil || result.job.ID == "" || result.job.ID != id {
			t.Fatalf("parallel submissions did not share a job ID: %+v", result)
		}
		if !result.duplicate {
			newJobs++
		}
	}
	var queued int
	if err := db.QueryRow("SELECT COUNT(*) FROM ansible_queue WHERE status = 'queued'").Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if newJobs != 1 || queued != 1 {
		t.Fatalf("parallel deliveries created %d jobs and %d work items", newJobs, queued)
	}

	if job, duplicate, err := q.submit(h, &hook.Request{}, selection, &replay); err != nil || !duplicate || job.ID != id {
		t.Fatalf("a new ID for the same signed body did not return the existing job: %+v, %t, %v", job, duplicate, err)
	}
	if _, _, err := q.submit(h, &hook.Request{}, selection, &conflict); !errors.Is(err, errDeliveryConflict) {
		t.Fatalf("conflicting content returned %v, want %v", err, errDeliveryConflict)
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = openAnsibleState(path)
	if err != nil {
		t.Fatal(err)
	}
	afterRestart := ansibleJobQueue{db: db, jobs: make(map[string]*ansibleJob)}
	job, duplicate, err := afterRestart.submit(h, &hook.Request{}, selection, &replay)
	if err != nil || !duplicate || job.ID != id || job.Status != "queued" || job.secretEnv != "STAGING_TOKEN" {
		t.Fatalf("replay after restart did not return pending job: %+v, %t, %v", job, duplicate, err)
	}
}

func TestAnsibleQueueRecoveryPreservesPendingWork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.sqlite")
	db, err := openAnsibleState(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { db.Close() }()

	job := ansibleJob{Hook: "deploy", Status: "queued", secretEnv: "DEPLOY_TOKEN"}
	run := persistedAnsibleRun{
		Playbook: "deploy.yml", Limit: "staging", Directory: t.TempDir(),
		Options: hook.AnsibleProfileOptions{Check: true, Tags: []string{"deploy"}, Forks: 2},
		Inputs:  hookInputs{RequestJSON: []byte(`{"service":"billing","replicas":3}`), Env: []string{"HOOK_REVISION=first"}, Files: []hook.FileParameter{{EnvName: "HOOK_FILE", Data: []byte{1, 2, 3}}}},
	}
	for _, id := range []string{"running-before-shutdown", "first-waiting", "second-waiting"} {
		job.ID = id
		inserted, err := enqueueAnsibleJob(db, "staging", job, run, nil)
		if err != nil || !inserted {
			t.Fatalf("could not queue %s: %v", id, err)
		}
	}
	active, _, err := claimAnsibleJob(db, "staging")
	if err != nil || active.ID != "running-before-shutdown" || active.StartedAt == nil {
		t.Fatalf("unexpected active job: %+v, %v", active, err)
	}
	// A legacy queued record has no execution data and cannot be resumed.
	_, err = db.Exec(`INSERT INTO github_deliveries VALUES ('old', 'old', X'01', 'old', 'OLD_TOKEN', '{"id":"old","status":"queued"}')`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = openAnsibleState(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{active.ID, "old"} {
		interrupted, err := loadAnsibleJob(db, id)
		if err != nil || interrupted.Status != "interrupted" || interrupted.FinishedAt == nil {
			t.Fatalf("expected interrupted job %s, got %+v, %v", id, interrupted, err)
		}
	}
	queues, err := pendingAnsibleQueues(db)
	if err != nil || len(queues) != 1 || queues[0] != "staging" {
		t.Fatalf("expected staging to resume, got %v, %v", queues, err)
	}
	for _, id := range []string{"first-waiting", "second-waiting"} {
		claimed, saved, err := claimAnsibleJob(db, "staging")
		if err != nil || claimed.ID != id || claimed.Status != "running" || claimed.secretEnv != "DEPLOY_TOKEN" {
			t.Fatalf("unexpected recovered job: %+v, %v", claimed, err)
		}
		if !reflect.DeepEqual(saved, run) {
			t.Fatalf("recovered execution input differs: %+v", saved)
		}
		claimed.Status = "succeeded"
		if err := finishAnsibleJob(db, claimed); err != nil {
			t.Fatal(err)
		}
		var hasRun bool
		err = db.QueryRow("SELECT run IS NOT NULL FROM ansible_queue WHERE job_id = ?", id).Scan(&hasRun)
		if err != nil || hasRun {
			t.Fatalf("finished job %s retained its execution input: %v", id, err)
		}
	}
}
