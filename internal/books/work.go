package books

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"sync"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

const (
	// Silo gives up on a plugin call after 10 seconds.
	answerWithin = 7 * time.Second
	// How long work goes on after that, and how long its answer is kept.
	workFor = 3 * time.Minute
	keepFor = 5 * time.Minute
)

type job struct {
	owner int
	begun time.Time
	done  chan struct{}
	res   *pluginv1.HandleHTTPResponse
}

// jobs runs calls that can take longer than Silo waits. The page then asks
// again for the answer.
type jobs struct {
	mu    sync.Mutex
	items map[string]*job
	wait  time.Duration
}

func newJobs() *jobs { return &jobs{items: map[string]*job{}, wait: answerWithin} }

func (j *jobs) run(owner int, work func(ctx context.Context) *pluginv1.HandleHTTPResponse) *pluginv1.HandleHTTPResponse {
	one := &job{owner: owner, begun: time.Now(), done: make(chan struct{})}
	id := randomID()
	j.mu.Lock()
	for k, old := range j.items {
		if time.Since(old.begun) > workFor+keepFor {
			delete(j.items, k)
		}
	}
	j.items[id] = one
	j.mu.Unlock()
	go func() {
		// Not the caller's context: Silo cancels that when it gives up.
		ctx, cancel := context.WithTimeout(context.Background(), workFor)
		defer cancel()
		one.res = work(ctx)
		close(one.done)
	}()
	return j.answer(id, owner)
}

// answer returns a job's result, or a 202 naming the job to ask for again.
// Only the account that started a job gets its answer.
func (j *jobs) answer(id string, owner int) *pluginv1.HandleHTTPResponse {
	j.mu.Lock()
	one := j.items[id]
	j.mu.Unlock()
	if one == nil || one.owner != owner {
		return fail(http.StatusNotFound, "Not found.")
	}
	timer := time.NewTimer(j.wait)
	defer timer.Stop()
	select {
	case <-one.done:
		j.mu.Lock()
		delete(j.items, id)
		j.mu.Unlock()
		return one.res
	case <-timer.C:
		return replyJSON(http.StatusAccepted, map[string]string{"job": id})
	}
}

func randomID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// limiter allows a number of actions per account and minute.
type limiter struct {
	mu    sync.Mutex
	max   int
	taken map[int][]time.Time
}

func newLimiter(perMinute int) *limiter {
	return &limiter{max: perMinute, taken: map[int][]time.Time{}}
}

// take counts one action, or returns how many seconds are left to wait.
func (l *limiter) take(user int, now time.Time) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	recent := l.taken[user][:0]
	for _, at := range l.taken[user] {
		if now.Sub(at) < time.Minute {
			recent = append(recent, at)
		}
	}
	if len(recent) >= l.max {
		l.taken[user] = recent
		return int((time.Minute-now.Sub(recent[0]))/time.Second) + 1
	}
	l.taken[user] = append(recent, now)
	return 0
}
