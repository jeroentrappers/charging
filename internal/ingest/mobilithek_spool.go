package ingest

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/appmire/charging/internal/datex"
	"github.com/appmire/charging/internal/store"
)

// keyedMutex provides per-key mutual exclusion (one lock per CPO id). lock(key)
// returns the unlock func. Per-key mutexes live for the process lifetime —
// bounded by the number of CPOs (dozens), so no eviction needed.
type keyedMutex struct {
	mu sync.Mutex
	m  map[string]*sync.Mutex
}

func (k *keyedMutex) lock(key string) func() {
	k.mu.Lock()
	if k.m == nil {
		k.m = make(map[string]*sync.Mutex)
	}
	mu := k.m[key]
	if mu == nil {
		mu = &sync.Mutex{}
		k.m[key] = mu
	}
	k.mu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// Durable push spool. The webhook handler enqueues each received push as a file;
// independent worker(s) drain it into the DB. This decouples receipt (fast +
// durable) from DB throughput, bounds memory, survives restarts, and lets us
// quarantine anything we can't handle. Layout under the spool dir:
//
//	incoming/    pending pushes, named <unixnano>-<hash>.<ext> (sorts = FIFO)
//	processing/  claimed by a worker (recovered to incoming on restart)
//	failed/      "to investigate": ingest errors + unhandled payloads, each with
//	             a <name>.reason sidecar
//
// Snapshot pushes are self-superseding, so losing throughput just means the next
// push catches up; nothing is lost as long as the file was written before 202.

// ErrSpoolFull signals backpressure: too many pending pushes, shed the request.
var ErrSpoolFull = errors.New("mobilithek spool full")

// maxSpoolDepth caps the incoming backlog; beyond it the handler returns 503 so
// the broker retries later instead of us buffering unboundedly.
const maxSpoolDepth = 20000

func spoolSub(dir, sub string) string { return filepath.Join(dir, sub) }

// SpoolPush durably enqueues a push body (already de-gzipped). Returns
// ErrSpoolFull when the backlog is too deep.
func SpoolPush(dir string, body []byte) error {
	inc := spoolSub(dir, "incoming")
	if err := os.MkdirAll(inc, 0o755); err != nil {
		return err
	}
	if ents, err := os.ReadDir(inc); err == nil && len(ents) >= maxSpoolDepth {
		return ErrSpoolFull
	}
	ext := "json"
	if firstNonSpace(body) == '<' {
		ext = "xml"
	}
	h := fnv.New64a()
	_, _ = h.Write(body)
	name := fmt.Sprintf("%020d-%016x.%s", time.Now().UnixNano(), h.Sum64(), ext)
	// Atomic publish: write to a hidden temp, then rename into place so a worker
	// never reads a partial file.
	tmp := filepath.Join(inc, "."+name+".tmp")
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(inc, name)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func firstNonSpace(b []byte) byte {
	for _, c := range b {
		switch c {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			return c
		}
	}
	return 0
}

// spoolBatch is how many oldest files one scanner pass claims per directory
// read. The scan (ReadDir + sort) is O(n) in the backlog, so doing it once per
// batch — not once per file, as the old per-worker claimOldest did — keeps drain
// throughput flat as the backlog grows (previously it collapsed at depth).
const spoolBatch = 500

// spoolRetryDelay is how long a worker waits after the database was unavailable.
// Variable so tests can shorten it.
var spoolRetryDelay = 5 * time.Second

// RunSpoolWorkers starts the drainer: a single scanner batch-claims the oldest
// incoming files into processing/ whenever one of a fixed pool of maxW workers
// is free, and hands the batch to it. Idle workers just block (cheap), so there's no
// autoscaling to do. Per-CPO locking (mobLocks) still lets different operators
// ingest in parallel. minW is accepted for signature compatibility and ignored.
func (e *Engine) RunSpoolWorkers(ctx context.Context, dir string, minW, maxW int) {
	if maxW < 1 {
		maxW = 1
	}
	_ = minW
	for _, sub := range []string{"incoming", "processing", "failed"} {
		if err := os.MkdirAll(spoolSub(dir, sub), 0o755); err != nil {
			e.Log.Error("mobilithek spool: mkdir", "dir", sub, "err", err)
		}
	}
	e.recoverProcessing(dir) // re-queue anything a previous crash left mid-flight

	ready, work := make(chan struct{}), make(chan []string)
	go e.spoolScanner(ctx, dir, ready, work)
	for i := 0; i < maxW; i++ {
		go e.spoolWorker(ctx, dir, ready, work)
	}
	if e.OnSpoolStats != nil {
		go e.spoolStats(ctx, dir, maxW)
	}
	e.Log.Info("mobilithek spool drainer started", "workers", maxW, "dir", dir)
}

// spoolScanner claims a batch of the oldest incoming files (rename into
// processing/) only once a worker has signalled on ready that it is free, and
// hands the batch straight to that worker, which ingests it coalesced per CPO.
// Claiming at hand-off time, not ahead of it, keeps two things true under a
// backlog: the waiting files stay in incoming/ (so the backlog gauge counts
// them), and each batch takes everything that piled up while the workers were
// busy, so "newest status per charge point wins" folds away more redundant
// pushes. processing/ only ever holds batches that a worker is applying. One
// ReadDir + sort per batch amortizes the O(n) scan.
func (e *Engine) spoolScanner(ctx context.Context, dir string, ready <-chan struct{}, work chan<- []string) {
	inc, proc := spoolSub(dir, "incoming"), spoolSub(dir, "processing")
	for {
		select {
		case <-ctx.Done():
			return
		case <-ready:
		}
		var batch []string
		for len(batch) == 0 {
			for _, n := range listOldest(inc, spoolBatch) {
				if os.Rename(filepath.Join(inc, n), filepath.Join(proc, n)) == nil {
					batch = append(batch, n)
				}
			}
			if len(batch) > 0 {
				break
			}
			select { // backlog empty — wait before re-scanning
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
		select {
		case work <- batch:
		case <-ctx.Done():
			for _, n := range batch { // don't strand the claimed batch
				_ = os.Rename(filepath.Join(proc, n), filepath.Join(inc, n))
			}
			return
		}
	}
}

// spoolStats reports the backlog / worker / failed gauges on a ticker.
func (e *Engine) spoolStats(ctx context.Context, dir string, workers int) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.OnSpoolStats(dirCount(spoolSub(dir, "incoming")), workers, dirCount(spoolSub(dir, "failed")))
		}
	}
}

func dirCount(dir string) int {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, ent := range ents {
		if !strings.HasPrefix(ent.Name(), ".") {
			n++
		}
	}
	return n
}

func (e *Engine) recoverProcessing(dir string) {
	proc, inc := spoolSub(dir, "processing"), spoolSub(dir, "incoming")
	ents, err := os.ReadDir(proc)
	if err != nil {
		return
	}
	for _, ent := range ents {
		_ = os.Rename(filepath.Join(proc, ent.Name()), filepath.Join(inc, ent.Name()))
	}
	if len(ents) > 0 {
		e.Log.Info("mobilithek spool: recovered in-flight pushes", "n", len(ents))
	}
}

// spoolWorker announces on ready that it is free, then processes the batch the
// scanner claims for it (files already in processing/), coalescing per CPO (see
// processSpoolBatch).
func (e *Engine) spoolWorker(ctx context.Context, dir string, ready chan<- struct{}, work <-chan []string) {
	proc, failed := spoolSub(dir, "processing"), spoolSub(dir, "failed")
	for {
		select {
		case <-ctx.Done():
			return
		case ready <- struct{}{}:
		}
		select {
		case <-ctx.Done():
			return
		case batch, ok := <-work:
			if !ok {
				return
			}
			e.processSpoolBatch(ctx, proc, failed, batch)
		}
	}
}

// processSpoolBatch reads a claimed batch of files (in processing/), parses each
// once — quarantining bad/unhandled payloads and applying eliso overlays per
// item — then applies the DATEX docs coalesced per CPO and removes the processed
// files. Parsing once here (not in applyDocsBatch) lets us quarantine precisely.
func (e *Engine) processSpoolBatch(ctx context.Context, proc, failed string, names []string) {
	docs := make([]*datex.AFIRDoc, 0, len(names))
	good := make([]string, 0, len(names))
	var retry []string // pushes the database was unavailable for
	var dbErr error
	for _, name := range names {
		path := filepath.Join(proc, name)
		body, err := os.ReadFile(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				e.toFailed(path, failed, name, "read error: "+err.Error())
			}
			continue
		}
		if handled, _, _, ierr := e.tryElisoOverlay(ctx, body); handled {
			if store.Unavailable(ierr) {
				retry = append(retry, name)
				dbErr = ierr
			} else if ierr != nil {
				e.toFailed(path, failed, name, "eliso ingest error: "+ierr.Error())
			} else {
				_ = os.Remove(path)
			}
			continue
		}
		doc, derr := datex.ParseAFIR(body)
		switch {
		case derr != nil:
			e.toFailed(path, failed, name, "parse error: "+derr.Error())
			continue
		case doc.Kind == "":
			e.toFailed(path, failed, name, "unhandled: payload matched no known AFIR publication")
			continue
		}
		if doc.Kind == "table" && e.TableArchiveDir != "" {
			e.archiveTable(body)
		}
		docs = append(docs, doc)
		good = append(good, name)
	}
	if _, err := e.applyDocsBatch(ctx, docs); err != nil {
		retry, dbErr = append(retry, good...), err
	} else {
		for _, name := range good {
			_ = os.Remove(filepath.Join(proc, name))
		}
	}
	if len(retry) == 0 {
		return
	}
	// The database was unavailable, so (part of) these pushes were not stored.
	// Put them back under their own names, which keeps their place in the queue,
	// and wait a moment before this worker takes work again.
	inc := filepath.Join(filepath.Dir(proc), "incoming")
	for _, name := range retry {
		if err := os.Rename(filepath.Join(proc, name), filepath.Join(inc, name)); err != nil {
			e.Log.Error("mobilithek spool: requeue", "file", name, "err", err)
		}
	}
	e.Log.Warn("mobilithek spool: database unavailable, requeued", "n", len(retry), "err", dbErr)
	select {
	case <-ctx.Done():
	case <-time.After(spoolRetryDelay):
	}
}

// listOldest returns up to n oldest incoming file names (FIFO by the unixnano
// prefix), skipping temp/hidden files. One ReadDir + sort per call — the scanner
// calls it once per batch, not once per file.
func listOldest(inc string, n int) []string {
	ents, err := os.ReadDir(inc)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(ents))
	for _, ent := range ents {
		name := ent.Name()
		if ent.IsDir() || strings.HasPrefix(name, ".") {
			continue // skip temp files
		}
		names = append(names, name)
	}
	sort.Strings(names) // unixnano prefix → FIFO
	if len(names) > n {
		names = names[:n]
	}
	return names
}

// archiveTable saves a copy of a table push (latest per content hash) for
// offline inspection of a source's structure.
func (e *Engine) archiveTable(body []byte) {
	if err := os.MkdirAll(e.TableArchiveDir, 0o755); err != nil {
		return
	}
	ext := "json"
	if firstNonSpace(body) == '<' {
		ext = "xml"
	}
	h := fnv.New64a()
	_, _ = h.Write(body)
	_ = os.WriteFile(filepath.Join(e.TableArchiveDir, fmt.Sprintf("table-%016x.%s", h.Sum64(), ext)), body, 0o644)
}

// toFailed quarantines a push for investigation, with a reason sidecar.
func (e *Engine) toFailed(procPath, failedDir, name, reason string) {
	dst := filepath.Join(failedDir, name)
	if err := os.Rename(procPath, dst); err != nil {
		_ = os.Remove(procPath)
		return
	}
	_ = os.WriteFile(dst+".reason", []byte(time.Now().UTC().Format(time.RFC3339)+" "+reason+"\n"), 0o644)
	e.Log.Warn("mobilithek push quarantined", "file", name, "reason", reason)
}
