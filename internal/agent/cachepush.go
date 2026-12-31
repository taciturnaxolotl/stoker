package agent

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"os"
	"sync"
	"time"
)

const (
	cachePushTimeout  = 30 * time.Minute
	cachePushRetry    = 30 * time.Second // doubles after each failure
	cachePushMaxRetry = time.Hour
)

// cachePusher uploads the newest build in the background. The queued path is
// kept on disk, because the deploy that built it often restarts this agent.
type cachePusher struct {
	file  string
	push  func(ctx context.Context, storePath string) error
	retry time.Duration
	wake  chan struct{}
	mu    sync.Mutex // guards file
}

func newCachePusher(file string, push func(context.Context, string) error) *cachePusher {
	return &cachePusher{file: file, push: push, retry: cachePushRetry, wake: make(chan struct{}, 1)}
}

// Queue replaces whatever is waiting: only the newest system is worth uploading.
func (p *cachePusher) Queue(storePath string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := writeJSONAtomic(p.file, storePath); err != nil {
		return err
	}
	select {
	case p.wake <- struct{}{}:
	default:
	}
	return nil
}

func (p *cachePusher) queued() (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	path, err := readJSONFile[string](p.file)
	if err != nil || path == nil {
		return "", err
	}
	return *path, nil
}

// finish clears storePath unless a newer build replaced it mid-upload.
func (p *cachePusher) finish(storePath string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	path, err := readJSONFile[string](p.file)
	if err != nil || path == nil || *path != storePath {
		return err
	}
	if err := os.Remove(p.file); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Run uploads queued builds until ctx ends, starting with any left from last time.
func (p *cachePusher) Run(ctx context.Context, logger *log.Logger) {
	delay := p.retry
	for {
		var retry <-chan time.Time
		if err := p.pushQueued(ctx, logger); ctx.Err() != nil {
			return
		} else if err != nil {
			logger.Printf("cache push failed, retrying in %s: %v", delay, err)
			retry = time.After(delay)
			delay = min(delay*2, cachePushMaxRetry)
		}
		select {
		case <-ctx.Done():
			return
		case <-p.wake:
			delay = p.retry
		case <-retry:
		}
	}
}

func (p *cachePusher) pushQueued(ctx context.Context, logger *log.Logger) error {
	storePath, err := p.queued()
	if err != nil || storePath == "" {
		return err
	}
	pushCtx, cancel := context.WithTimeout(ctx, cachePushTimeout)
	defer cancel()
	if err := p.push(pushCtx, storePath); err != nil {
		return err
	}
	logger.Printf("pushed %s to the cache", storePath)
	return p.finish(storePath)
}
