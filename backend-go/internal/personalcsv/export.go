package personalcsv

import (
	"context"
	"crypto/rand"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"player-stats-backend-go/internal/importer"
	"player-stats-backend-go/internal/storage"
)

const maxExportBytes = 32 << 20
const exportTTL = 30 * time.Minute

var errExportSize = errors.New("导出超过 32 MiB，请缩小日期范围")

type Export struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	From    string `json:"fromDate"`
	To      string `json:"toDate"`
	Rows    int    `json:"rows"`
	Message string `json:"message,omitempty"`
	importer.EventCoverage
}

type exportJob struct {
	Export
	subject Subject
	server  string
	path    string
	expires time.Time
}

type exports struct {
	root    string
	context context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	workers sync.WaitGroup
	slots   chan struct{}
	jobs    map[string]*exportJob
	closed  bool
}

func newExports(root string) (*exports, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".csv")
		if ok && codePattern.MatchString(id) && entry.Type().IsRegular() {
			if err := os.Remove(filepath.Join(root, entry.Name())); err != nil {
				return nil, err
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	jobs := &exports{root: root, context: ctx, cancel: cancel, slots: make(chan struct{}, 2), jobs: make(map[string]*exportJob)}
	jobs.workers.Add(1)
	go jobs.cleanup()
	return jobs, nil
}

func (e *exports) acquire() bool {
	select {
	case e.slots <- struct{}{}:
		return true
	default:
		return false
	}
}
func (e *exports) release() { <-e.slots }

func (e *exports) cleanup() {
	defer e.workers.Done()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-e.context.Done():
			return
		case now := <-ticker.C:
			e.mu.Lock()
			for id, job := range e.jobs {
				if !job.expires.IsZero() && !now.Before(job.expires) {
					if job.path != "" {
						_ = os.Remove(job.path)
					}
					delete(e.jobs, id)
				}
			}
			e.mu.Unlock()
		}
	}
}

func (e *exports) close() {
	e.mu.Lock()
	e.closed = true
	e.cancel()
	e.mu.Unlock()
	e.workers.Wait()
	for _, job := range e.jobs {
		if job.path != "" {
			_ = os.Remove(job.path)
		}
	}
}

func (s *Service) StartExport(ctx context.Context, subject Subject, input Range) (Export, error) {
	from, to, err := s.bounds(input)
	if err != nil {
		return Export{}, err
	}
	if err := s.require(ctx, subject, input.Server); err != nil {
		return Export{}, err
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return Export{}, err
	}
	job := &exportJob{
		Export:  Export{ID: hex.EncodeToString(random[:]), State: "running", From: from.Format(formatDate), To: to.Format(formatDate)},
		subject: subject, server: input.Server,
	}
	e := s.jobs
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || len(e.jobs) >= 24 {
		return Export{}, ErrBusy
	}
	for _, existing := range e.jobs {
		if existing.subject.Actor == subject.Actor && existing.State == "running" {
			return Export{}, ErrBusy
		}
	}
	if !e.acquire() {
		return Export{}, ErrBusy
	}
	e.jobs[job.ID] = job
	e.workers.Add(1)
	go s.runExport(job, from, to)
	return job.Export, nil
}

func (s *Service) runExport(job *exportJob, from, to time.Time) {
	defer s.jobs.workers.Done()
	defer s.jobs.release()
	ctx, cancel := context.WithTimeout(s.jobs.context, 3*time.Minute)
	defer cancel()
	path, rows, coverage, err := s.createFile(ctx, job, from, to)
	s.jobs.mu.Lock()
	defer s.jobs.mu.Unlock()
	job.expires = time.Now().Add(exportTTL)
	if err != nil {
		job.State = "failed"
		job.Message = "导出未完成，请缩小范围后重试"
		if errors.Is(err, errExportSize) {
			job.Message = errExportSize.Error()
		}
		return
	}
	job.State, job.path, job.Rows, job.EventCoverage = "ready", path, rows, coverage
}

func (s *Service) createFile(ctx context.Context, job *exportJob, from, to time.Time) (string, int, importer.EventCoverage, error) {
	var coverage importer.EventCoverage
	if err := s.require(ctx, job.subject, job.server); err != nil {
		return "", 0, coverage, err
	}
	path := filepath.Join(s.jobs.root, job.ID+".csv")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", 0, coverage, err
	}
	complete := false
	defer func() {
		_ = file.Close()
		if !complete {
			_ = os.Remove(path)
		}
	}()
	writer := csv.NewWriter(&limitedWriter{file: file, remaining: maxExportBytes})
	if err = writer.Write([]string{"服务器", "日期", "时间", "玩家", "动作", "X", "Y", "Z", "维度", "X2", "Y2", "Z2", "维度2", "详细信息1", "详细信息2"}); err != nil {
		return "", 0, coverage, err
	}
	rows := 0
	coverage, err = s.source.VisitPersonalEvents(ctx, job.server, job.subject.Player, from, to, func(row importer.LogQueryRow) error {
		rows++
		return writer.Write([]string{job.server, row.Date, row.Time, safeCell(row.PlayerName), safeCell(row.Action),
			safeCell(row.X), safeCell(row.Y), safeCell(row.Z), safeCell(row.Dimension),
			safeCell(row.X2), safeCell(row.Y2), safeCell(row.Z2), safeCell(row.Dimension2), safeCell(row.Detail1), safeCell(row.Detail2)})
	})
	if err != nil {
		return "", 0, coverage, err
	}
	writer.Flush()
	if err = writer.Error(); err != nil {
		return "", 0, coverage, err
	}
	if err = file.Close(); err != nil {
		return "", 0, coverage, err
	}
	complete = true
	return path, rows, coverage, nil
}

type limitedWriter struct {
	file      io.Writer
	remaining int
}

func (w *limitedWriter) Write(data []byte) (int, error) {
	if len(data) > w.remaining {
		return 0, errExportSize
	}
	n, err := w.file.Write(data)
	w.remaining -= n
	return n, err
}

func safeCell(value string) string {
	trimmed := strings.TrimLeft(value, " \t\r\n\ufeff")
	if trimmed != "" && strings.ContainsRune("=+-@", rune(trimmed[0])) {
		if trimmed == "-" {
			return value
		}
		if _, err := strconv.ParseFloat(trimmed, 64); err == nil {
			return value
		}
		return "'" + value
	}
	return value
}

func (s *Service) authorizedJob(ctx context.Context, subject Subject, id string) (exportJob, error) {
	s.jobs.mu.Lock()
	job := s.jobs.jobs[id]
	if job == nil || subject.Actor == "" || job.subject.Actor != subject.Actor ||
		storage.Fold(job.subject.Player) != storage.Fold(subject.Player) ||
		(!job.expires.IsZero() && !time.Now().Before(job.expires)) {
		s.jobs.mu.Unlock()
		return exportJob{}, ErrMissing
	}
	copy := *job
	s.jobs.mu.Unlock()
	return copy, s.require(ctx, subject, copy.server)
}

func (s *Service) Status(ctx context.Context, subject Subject, id string) (Export, error) {
	job, err := s.authorizedJob(ctx, subject, id)
	return job.Export, err
}

func (s *Service) Download(ctx context.Context, subject Subject, id string) (*os.File, error) {
	job, err := s.authorizedJob(ctx, subject, id)
	if err != nil {
		return nil, err
	}
	if job.State != "ready" {
		return nil, ErrBusy
	}
	file, err := os.Open(job.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrMissing
	}
	return file, err
}
