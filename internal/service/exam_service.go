package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"paperly/internal/config"
	"paperly/internal/domain"
	"paperly/internal/storage"
)

// ExamService handles exam upload, query, update, and soft-delete.
type ExamService struct {
	repo     domain.ExamRepository
	pageRepo domain.PageRepository
	dataDir  string
	// txm wraps the exam-row + page-row writes of Upload in one transaction.
	// Wired separately so callers that never upload keep their constructor
	// signature (same pattern as KidService's constructor-injected triple).
	txm domain.TxManager
	// SQLite can reuse a rolled-back ID before its directory has been removed.
	uploadWriter chan struct{}
	assetLock    sync.Locker
	// image supplies the WebP compression tier used during upload (adjustable on the settings page).
	image *ImageSettings
}

// NewExamService constructs the exam service. dataDir is the runtime data root; image
// supplies the compression tier. A nil image falls back to the balanced tier so the
// service never becomes unusable for lack of config.
func NewExamService(repo domain.ExamRepository, pageRepo domain.PageRepository, dataDir string, image *ImageSettings) *ExamService {
	if image == nil {
		image = NewImageSettings(config.Image{}, "")
	}
	return &ExamService{repo: repo, pageRepo: pageRepo, dataDir: dataDir, image: image, uploadWriter: make(chan struct{}, 1)}
}

// WithTxManager wires the transaction manager needed by the atomic upload path
// (exam row + page rows in one transaction). Kept separate from NewExamService
// so existing callers (and tests) that never upload keep their constructor signature.
func (s *ExamService) WithTxManager(txm domain.TxManager) *ExamService {
	s.txm = txm
	return s
}

// WithAssetLock serializes upload commits with backups and worker file moves.
func (s *ExamService) WithAssetLock(lock sync.Locker) *ExamService {
	s.assetLock = lock
	return s
}

// MaxUploadPages caps the page images of one upload (also the post-ops total,
// see maxPagesAfterOps).
const MaxUploadPages = 50

type PageFile struct {
	Open     func() (io.ReadCloser, error)
	Reader   io.Reader
	FileName string
	FileSize int64
}

type UploadExamReq struct {
	Pages         []PageFile // at least 1 page, at most MaxUploadPages
	Title         *string    // exam title; the frontend pre-fills via genTitle, editable or empty
	SubjectID     *int64
	Grade         *int    // 1~12
	ExamType      *int    // nil or a valid exam type
	ExamDate      *string // "YYYY-MM-DD"
	KidID         *int64  // attribution; NULL = unattributed
	UploadedBy    int     // 1=parent 2=kid (decided by the handler from identity)
	Summary       *string
	SummarySource *int
}

// UpdateExamReq is the input for updating exam metadata (whole-record PUT: nil clears the field).
type UpdateExamReq struct {
	Original      *domain.ExamFields
	Title         *string
	SubjectID     *int64
	Grade         *int
	ExamType      *int
	ExamDate      *string
	KidID         *int64
	SummarySource *int
}

func validateGradeAndExamType(grade, examType *int) error {
	if grade != nil && (*grade < domain.GradeMin || *grade > domain.GradeMax) {
		return fmt.Errorf("%w: grade must be %d-%d", domain.ErrInvalidInput, domain.GradeMin, domain.GradeMax)
	}
	if examType != nil && !domain.ValidExamType(*examType) {
		return fmt.Errorf("%w: invalid exam_type: %d", domain.ErrInvalidInput, *examType)
	}
	return nil
}

// A crash can leave files for an uncommitted ID. Preserve them outside the
// asset tree and only let rollback remove a directory this upload created.
func createExamDir(dataDir, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	if err := os.Mkdir(path, 0o750); !errors.Is(err, os.ErrExist) {
		return err
	}
	orphan, err := os.MkdirTemp(dataDir, "orphan-exam-*")
	if err != nil {
		return err
	}
	if err := os.Rename(path, filepath.Join(orphan, filepath.Base(path))); err != nil {
		_ = os.Remove(orphan)
		return fmt.Errorf("isolate existing exam directory: %w", err)
	}
	return os.Mkdir(path, 0o750)
}

// Upload uploads an exam: validate → stage pages and hash → INSERT exams → move
// files → INSERT pages. The exam row and the page rows share one transaction: any
// failure rolls the rows back and removes written files, leaving neither orphan page
// rows nor a file-less husk exam.
func (s *ExamService) Upload(ctx context.Context, req UploadExamReq) (*domain.Exam, int64, error) {
	// 1. Validate
	if len(req.Pages) == 0 {
		return nil, 0, fmt.Errorf("%w: at least 1 page image required", domain.ErrInvalidInput)
	}
	if len(req.Pages) > MaxUploadPages {
		return nil, 0, fmt.Errorf("%w: no more than %d pages per upload", domain.ErrInvalidInput, MaxUploadPages)
	}
	if err := validateGradeAndExamType(req.Grade, req.ExamType); err != nil {
		return nil, 0, err
	}
	if err := validateAttribution(req.KidID); err != nil {
		return nil, 0, err
	}
	if err := validateAttribution(req.SubjectID); err != nil {
		return nil, 0, err
	}
	if err := validateSummarySource(req.SummarySource); err != nil {
		return nil, 0, err
	}

	examDate, err := parseDate(req.ExamDate)
	if err != nil {
		return nil, 0, err
	}

	// 2. Stage one WebP at a time before taking the writer lock.
	_, tempAbs, staged, err := s.stageOpsWorkspace(ctx, req.Pages)
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		if err := os.RemoveAll(tempAbs); err != nil {
			slog.Warn("remove upload workspace", "error", err)
		}
	}()

	// 3. Move files and insert rows under the writer lock through rollback cleanup.
	if s.txm == nil {
		return nil, 0, fmt.Errorf("upload exam: write path not configured")
	}
	p := &domain.Exam{
		Title:         req.Title,
		SubjectID:     req.SubjectID,
		Grade:         req.Grade,
		ExamType:      req.ExamType,
		ExamDate:      examDate,
		KidID:         req.KidID,
		UploadedBy:    req.UploadedBy,
		Summary:       req.Summary,
		SummarySource: req.SummarySource,
		Status:        domain.ExamStatusActive,
	}
	select {
	case s.uploadWriter <- struct{}{}:
		defer func() { <-s.uploadWriter }()
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
	if s.assetLock != nil {
		s.assetLock.Lock()
		defer s.assetLock.Unlock()
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
	}
	var id int64
	var created *domain.Exam
	var dir string // created inside the tx; swept on any failure (see below)
	err = s.txm.WithinTx(ctx, func(tx domain.Tx) error {
		examRepo := s.repo.WithTx(tx)
		pageRepo := s.pageRepo.WithTx(tx)
		newID, err := examRepo.Insert(ctx, p)
		if err != nil {
			return fmt.Errorf("insert exam: %w", err)
		}
		id = newID
		path := storage.PageDir(s.dataDir, id)
		if err := createExamDir(s.dataDir, path); err != nil {
			return fmt.Errorf("mkdir exam dir: %w", err)
		}
		dir = path
		for i, st := range staged {
			if err := ctx.Err(); err != nil {
				return err
			}
			rel := storage.PageRel(id, i+1, "webp")
			if err := os.Rename(filepath.Join(s.dataDir, st.Path), filepath.Join(s.dataDir, rel)); err != nil {
				return fmt.Errorf("move page %d: %w", i+1, err)
			}
			page := &domain.Page{
				ExamID:    id,
				PageIndex: i + 1,
				FilePath:  rel,
				SHA256:    st.SHA256,
			}
			if _, err := pageRepo.Insert(ctx, page); err != nil {
				return fmt.Errorf("insert page %d: %w", i+1, err)
			}
		}
		created, err = examRepo.GetByID(ctx, id)
		if err != nil {
			return fmt.Errorf("reload created exam: %w", err)
		}
		return nil
	})
	if err != nil {
		if dir != "" {
			if cleanupErr := os.RemoveAll(dir); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("clean up failed upload: %w", cleanupErr))
			}
		}
		return nil, 0, err
	}

	return created, id, nil
}

// List cursor-queries exams, returning this page plus the next cursor.
func (s *ExamService) List(ctx context.Context, f domain.ListExamFilter) ([]*domain.Exam, int64, error) {
	return s.repo.List(ctx, f)
}

// Get returns the exam by id (soft-deleted ones are also reachable; List filters visibility).
func (s *ExamService) Get(ctx context.Context, id int64) (*domain.Exam, error) {
	return getExam(ctx, s.repo, id)
}

func getExam(ctx context.Context, repo domain.ExamRepository, id int64) (*domain.Exam, error) {
	p, err := repo.GetByID(ctx, id)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return p, nil
}

func (s *ExamService) GetDetail(ctx context.Context, id int64) (*domain.Exam, []*domain.Page, error) {
	var p *domain.Exam
	var pages []*domain.Page
	err := s.repo.WithinReadTx(ctx, func(tx domain.Tx) error {
		var err error
		p, err = getExam(ctx, s.repo.WithTx(tx), id)
		if err != nil {
			return err
		}
		pages, err = s.pageRepo.WithTx(tx).ListByExam(ctx, id)
		if err != nil {
			return fmt.Errorf("list exam pages: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return p, pages, nil
}

// PageFileResult is the page-image read result: bytes + inferred Content-Type + owning exam.
// ExamID lets the caller verify ownership (kid audience must check the exam's kid_id; see handler).
type PageFileResult struct {
	Data        []byte
	ContentType string
	ExamID      int64
}

// GetPageFile reads a page's raw image bytes for preview/download.
//
// Security: file_path comes from the DB and should in theory be inside dataDir; a
// containment check is still done to prevent reading files outside dataDir if the DB
// is polluted or a migration writes a bad path (directory traversal).
func (s *ExamService) GetPageFile(ctx context.Context, pageID int64) (*PageFileResult, error) {
	page, err := s.pageRepo.GetByID(ctx, pageID)
	if err != nil {
		return nil, err
	}

	rel, err := pageRelativePath(page)
	if err != nil {
		return nil, err
	}
	absFile := filepath.Join(s.dataDir, filepath.FromSlash(rel))

	data, err := os.ReadFile(absFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("read page file: %w", err)
	}
	// The DB can point to a new position before the worker swaps the files.
	if sha256Hex(data) != page.SHA256 {
		return nil, fmt.Errorf("%w: page content does not match its record", domain.ErrInvalidState)
	}

	ct := "application/octet-stream"
	if ext := strings.ToLower(filepath.Ext(absFile)); ext != "" {
		if m, ok := contentTypeByExt[ext]; ok {
			ct = m
		}
	}
	return &PageFileResult{Data: data, ContentType: ct, ExamID: page.ExamID}, nil
}

// contentTypeByExt covers only the image types this project allows (storage whitelist).
var contentTypeByExt = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".webp": "image/webp",
	".gif":  "image/gif",
}

// Update updates exam metadata (whole-record PUT: nil clears the field).
func (s *ExamService) Update(ctx context.Context, id int64, req UpdateExamReq) (*domain.Exam, error) {
	existing, err := s.repo.GetByID(ctx, id)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, domain.ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	if err := validateGradeAndExamType(req.Grade, req.ExamType); err != nil {
		return nil, err
	}
	if err := validateAttribution(req.KidID); err != nil {
		return nil, err
	}
	if err := validateAttribution(req.SubjectID); err != nil {
		return nil, err
	}
	if err := validateSummarySource(req.SummarySource); err != nil {
		return nil, err
	}

	examDate, err := parseDate(req.ExamDate)
	if err != nil {
		return nil, err
	}

	existing.Title = req.Title
	existing.SubjectID = req.SubjectID
	existing.Grade = req.Grade
	existing.ExamType = req.ExamType
	existing.ExamDate = examDate
	existing.KidID = req.KidID

	if err := s.repo.Update(ctx, existing, req.Original); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("update exam: %w", err)
	}

	updated, err := s.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("%w: exam %d: %w", domain.ErrCommitRead, id, err)
	}
	return updated, nil
}

// Delete soft-deletes the exam (disk files are kept; hard deletion belongs to a
// cascade flow implemented in a later phase).
func (s *ExamService) Delete(ctx context.Context, id int64) error {
	err := s.repo.SoftDelete(ctx, id)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("delete exam: %w", err)
	}
	return nil
}

// Restore brings a soft-deleted exam back to active.
//
// Only status=deleted exams can be restored; calling it on an active exam →
// ErrInvalidState, so restoring an undeleted exam is not silently treated as success.
// Attribution is unrestricted: restore and delete are a symmetric pair — whoever can
// delete can restore (kid-side attribution checks live in the handler, same basis as
// Delete).
func (s *ExamService) Restore(ctx context.Context, id int64) (*domain.Exam, []*domain.Page, error) {
	existing, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if existing.Status != domain.ExamStatusDeleted {
		return nil, nil, fmt.Errorf("%w: exam is not deleted, nothing to restore", domain.ErrInvalidState)
	}
	if err := s.repo.Restore(ctx, id); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, nil, domain.ErrNotFound
		}
		return nil, nil, fmt.Errorf("restore exam: %w", err)
	}
	exam, pages, err := s.GetDetail(ctx, id)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: exam %d: %w", domain.ErrCommitRead, id, err)
	}
	return exam, pages, nil
}

func sha256Hex(blob []byte) string {
	sum := sha256.Sum256(blob)
	return hex.EncodeToString(sum[:])
}

// parseDate parses "YYYY-MM-DD" (exam_date input); nil is returned for a nil pointer
// or an empty string.
func parseDate(s *string) (*time.Time, error) {
	if s == nil || strings.TrimSpace(*s) == "" {
		return nil, nil
	}
	t, err := time.Parse("2006-01-02", strings.TrimSpace(*s))
	if err != nil {
		return nil, fmt.Errorf("%w: exam date must be YYYY-MM-DD", domain.ErrInvalidInput)
	}
	return &t, nil
}

// validateAttribution validates attribution foreign keys (kid_id / subject_id): nil =
// unset, allowed; a non-nil value must be a positive integer, since 0/negative would
// trigger a foreign-key error or make the exam silently vanish from student lists.
func validateAttribution(id *int64) error {
	if id != nil && *id <= 0 {
		return fmt.Errorf("%w: owner id must be a positive integer", domain.ErrInvalidInput)
	}
	return nil
}

// validateSummarySource rejects out-of-range summary_source values so a tampered
// request cannot persist an unknown provenance (nil = unset, allowed).
func validateSummarySource(v *int) error {
	if v != nil && !domain.SummarySource(*v).Valid() {
		return fmt.Errorf("%w: invalid summary source", domain.ErrInvalidInput)
	}
	return nil
}
