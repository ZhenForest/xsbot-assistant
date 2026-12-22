package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Keep the existing per-run storage budget and legacy image snapshots.
// Paths depend only on the run ID, never on a file's display name.
const retryMediaLimit = 28 << 20

func (p *assistant) retryMediaPath(id string) string {
	return filepath.Join(p.dir, "state", "images", id+".json")
}

// Stage a multi-message answer before its first send. Single messages only
// need staging on a definite failure with retries left.
func (p *assistant) saveRetryMedia(r *runRecord) error {
	pending := r.Pending
	if pending.MediaDigest != "" {
		return nil
	}
	data, err := encode(pending.media, retryMediaLimit)
	if err != nil {
		return err
	}
	if err = writeFile(p.retryMediaPath(r.ID), data); err != nil {
		return err
	}
	pending.MediaDigest = fmt.Sprintf("%x", sha256.Sum256(data))
	return nil
}

func (p *assistant) restoreRetryMedia(r *runRecord) error {
	data, err := readFile(p.retryMediaPath(r.ID), retryMediaLimit)
	if err != nil {
		return err
	}
	var content answerContent
	var restored pendingReply
	if fmt.Sprintf("%x", sha256.Sum256(data)) != r.Pending.MediaDigest ||
		json.Unmarshal(data, &content) != nil || restored.setAnswer(content) != nil ||
		len(restored.media) == 0 || restored.Entry.Assistant != r.Pending.Entry.Assistant {
		return errors.New("retry_media_invalid")
	}
	r.Pending.media = restored.media
	return nil
}

func (p *assistant) removeRetryMedia(id string) {
	if !opaqueID(id) {
		return
	}
	if err := os.Remove(p.retryMediaPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		p.host.Log("WARN", "retry_media_cleanup_failed "+id)
	}
}

// Called once, after all ledgers have recovered and before the scheduler starts.
func (p *assistant) pruneRetryMedia() error {
	dir := filepath.Join(p.dir, "state", "images")
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	keep := make(map[string]bool)
	for _, stat := range p.progress {
		if r := stat.Pending; r != nil && r.Pending != nil && r.Pending.MediaDigest != "" {
			keep[r.ID] = true
		}
	}
	for _, f := range files {
		if !f.Type().IsRegular() {
			continue
		}
		id, ok := strings.CutSuffix(f.Name(), ".json")
		if ok && opaqueID(id) && !keep[id] {
			p.removeRetryMedia(id)
		}
		// A hard stop during writeFile may also leave its private temporary file.
		if strings.HasPrefix(f.Name(), ".assistant-") {
			if err := os.Remove(filepath.Join(dir, f.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}
