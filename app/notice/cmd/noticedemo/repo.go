package main

import (
	"bytes"
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	adminbiz "github.com/go-pantheon/lares/app/notice/internal/admin/biz"
	httpbiz "github.com/go-pantheon/lares/app/notice/internal/http/biz"
)

var (
	_ httpbiz.NoticeRepo  = (*memoryRepo)(nil)
	_ adminbiz.NoticeRepo = (*memoryRepo)(nil)
)

type blocker struct {
	entered chan struct{}
	release <-chan struct{}
	once    sync.Once
}

func newBlocker(release <-chan struct{}) *blocker {
	return &blocker{
		entered: make(chan struct{}),
		release: release,
	}
}

func (b *blocker) wait(ctx context.Context) error {
	b.once.Do(func() {
		close(b.entered)
	})

	select {
	case <-b.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type memoryRepo struct {
	mu         sync.Mutex
	notices    []*adminbiz.Notice
	nextID     int64
	httpCalls  int
	adminCalls int
	httpErr    error
	httpPanic  string
	adminErr   error
	httpBlock  *blocker
	adminBlock *blocker
}

func newMemoryRepo(items ...*adminbiz.Notice) *memoryRepo {
	repo := &memoryRepo{
		notices: make([]*adminbiz.Notice, 0, len(items)),
		nextID:  1,
	}

	for _, item := range items {
		cp := *item
		if cp.Id <= 0 {
			cp.Id = repo.nextID
		}

		if cp.Id >= repo.nextID {
			repo.nextID = cp.Id + 1
		}

		repo.notices = append(repo.notices, &cp)
	}

	return repo
}

func (r *memoryRepo) callCounts() (httpCalls, adminCalls int) {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.httpCalls, r.adminCalls
}

func (r *memoryRepo) setNotices(items ...*adminbiz.Notice) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.notices = make([]*adminbiz.Notice, 0, len(items))

	for _, item := range items {
		cp := *item
		if cp.Id <= 0 {
			cp.Id = r.nextID
		}

		if cp.Id >= r.nextID {
			r.nextID = cp.Id + 1
		}

		r.notices = append(r.notices, &cp)
	}
}

func (r *memoryRepo) setErrors(httpErr, adminErr error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.httpErr = httpErr
	r.adminErr = adminErr
}

func (r *memoryRepo) setHTTPPanic(msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.httpPanic = msg
}

func (r *memoryRepo) setBlockers(httpBlock, adminBlock *blocker) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.httpBlock = httpBlock
	r.adminBlock = adminBlock
}

func (r *memoryRepo) NoticeList(ctx context.Context, now time.Time) ([]*httpbiz.Notice, error) {
	r.mu.Lock()
	r.httpCalls++
	block := r.httpBlock
	panicMsg := r.httpPanic
	injectErr := r.httpErr
	r.mu.Unlock()

	if block != nil {
		if err := block.wait(ctx); err != nil {
			return nil, err
		}
	}

	if panicMsg != "" {
		panic(panicMsg)
	}

	if injectErr != nil {
		return nil, injectErr
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	list := make([]*httpbiz.Notice, 0, len(r.notices))

	for _, item := range r.notices {
		if !item.StartTime.After(now) && !item.EndTime.Before(now) {
			list = append(list, &httpbiz.Notice{
				Title:     item.Title,
				Content:   item.Content,
				StartTime: item.StartTime,
				EndTime:   item.EndTime,
			})
		}
	}

	return list, nil
}

func (r *memoryRepo) GetList(_ context.Context, index, size int64) ([]*adminbiz.Notice, error) {
	r.mu.Lock()
	r.adminCalls++
	injectErr := r.adminErr
	r.mu.Unlock()

	if injectErr != nil {
		return nil, injectErr
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	total := int64(len(r.notices))

	if index < 0 {
		index = 0
	}

	if index >= total || size <= 0 {
		return make([]*adminbiz.Notice, 0), nil
	}

	end := index + size
	if end > total {
		end = total
	}

	list := make([]*adminbiz.Notice, 0, end-index)

	for _, item := range r.notices[index:end] {
		cp := *item
		list = append(list, &cp)
	}

	return list, nil
}

func (r *memoryRepo) Count(_ context.Context) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.adminErr != nil {
		return 0, r.adminErr
	}

	return int64(len(r.notices)), nil
}

func (r *memoryRepo) GetById(ctx context.Context, id int64) (*adminbiz.Notice, error) {
	r.mu.Lock()
	r.adminCalls++
	block := r.adminBlock
	injectErr := r.adminErr
	r.mu.Unlock()

	if block != nil {
		if err := block.wait(ctx); err != nil {
			return nil, err
		}
	}

	if injectErr != nil {
		return nil, injectErr
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	for _, item := range r.notices {
		if item.Id == id {
			cp := *item
			return &cp, nil
		}
	}

	return nil, xerrors.APINotFound("id=%d", id)
}

func (r *memoryRepo) UpdateById(_ context.Context, notice *adminbiz.Notice) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	for i, item := range r.notices {
		if item.Id == notice.Id {
			cp := *notice
			cp.CreatedAt = item.CreatedAt
			cp.UpdatedAt = time.Now()
			r.notices[i] = &cp

			return nil
		}
	}

	return xerrors.APINotFound("id=%d", notice.Id)
}

func (r *memoryRepo) Insert(_ context.Context, notice *adminbiz.Notice) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	cp := *notice
	cp.Id = r.nextID
	cp.CreatedAt = now
	cp.UpdatedAt = now
	r.nextID++
	r.notices = append(r.notices, &cp)

	notice.Id = cp.Id
	notice.CreatedAt = cp.CreatedAt
	notice.UpdatedAt = cp.UpdatedAt

	return nil
}

func (r *memoryRepo) DeleteById(_ context.Context, id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	for i, item := range r.notices {
		if item.Id == id {
			r.notices = append(r.notices[:i], r.notices[i+1:]...)
			return nil
		}
	}

	return xerrors.APINotFound("id=%d", id)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

func (b *syncBuffer) len() int {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Len()
}

func (b *syncBuffer) since(offset int) string {
	b.mu.Lock()
	defer b.mu.Unlock()

	raw := b.buf.String()
	if offset < 0 || offset >= len(raw) {
		return ""
	}

	return raw[offset:]
}

type statusRecorder struct {
	header http.Header
	code   int
}

func newStatusRecorder() *statusRecorder {
	return &statusRecorder{header: make(http.Header)}
}

func (r *statusRecorder) Header() http.Header { return r.header }

func (r *statusRecorder) Write(p []byte) (int, error) {
	if r.code == 0 {
		r.code = http.StatusOK
	}

	return len(p), nil
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.code == 0 {
		r.code = code
	}
}
