package main

import (
	"crypto/sha256"
	"errors"
	"path/filepath"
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
	h := &hook.Hook{ID: "deploy-staging"}
	selection := ansibleSelection{targetAlias: queueName, target: hook.AnsibleTarget{
		Queue: queueName, SecretEnv: "STAGING_TOKEN",
	}}
	q := ansibleJobQueue{
		db:     db,
		jobs:   make(map[string]*ansibleJob),
		queues: map[string][]ansibleWork{queueName: nil}, // Keep the worker paused.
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
	if newJobs != 1 || len(q.queues[queueName]) != 1 {
		t.Fatalf("parallel deliveries created %d jobs and %d work items", newJobs, len(q.queues[queueName]))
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
	if err != nil || !duplicate || job.ID != id || job.Status != "interrupted" || job.FinishedAt == nil || job.secretEnv != "STAGING_TOKEN" {
		t.Fatalf("replay after restart did not return interrupted job: %+v, %t, %v", job, duplicate, err)
	}
}
