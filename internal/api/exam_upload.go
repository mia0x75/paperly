package api

import (
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/labstack/echo/v5"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"mime/multipart"

	"paperly/internal/api/dto"
	"paperly/internal/domain"
	httpmw "paperly/internal/http/middleware"
	"paperly/internal/service"
	"paperly/internal/storage"
)

// Layer ownership of the upload size caps: this handler does the cheap
// header-only refusal (DecodeConfig, no full decode) using storage's dimension
// caps; the service layer owns the authoritative checks (storage.MaxUploadBytes
// per-file cap and storage.ImageToWebP's dimension check before decoding).

// uploadReadTimeout matches the frontend's five-minute upload timeout: the
// single deadline covers waiting in the gate queue and reading the body.
const uploadReadTimeout = 5 * time.Minute

// Keep response writes terminal: a successfully written rejection returns nil.
func (h *ExamHandler) withUploadSlot(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		// Echo's server ReadTimeout is 30s; uploads can wait in the queue and
		// then stream a large multipart body, so extend this request's deadline.
		if err := http.NewResponseController(c.Response()).SetReadDeadline(time.Now().Add(uploadReadTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			c.Logger().Warn("set upload read deadline", "error", err)
		}
		if h.gate != nil {
			if err := h.gate.AcquireContext(c.Request().Context()); err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return fail(c, CodeInternal, "upload cancelled", err.Error())
				}
				return failTooMany(c, "system busy, retry later")
			}
			defer h.gate.Release()
		}
		return next(c)
	}
}

// Upload handles POST /api/exams/upload (multipart: N file fields + metadata).
func (h *ExamHandler) Upload(c *echo.Context) error {
	form, err := c.MultipartForm()
	if err != nil {
		return fail(c, CodeInvalidBody, "invalid multipart form", err.Error())
	}
	fileHeaders := form.File["file"]
	if len(fileHeaders) == 0 {
		return fail(c, CodeValidation, "missing file field", "")
	}
	pages := make([]service.PageFile, 0, len(fileHeaders))
	for _, fh := range fileHeaders {
		pf, err := readUploadFile(c, fh)
		if err != nil {
			return err
		}
		pages = append(pages, pf)
	}

	grade, err := optIntForm(c, "grade")
	if err != nil {
		return fail(c, CodeValidation, "invalid grade", c.FormValue("grade"))
	}
	examType, err := optIntForm(c, "exam_type")
	if err != nil {
		return fail(c, CodeValidation, "invalid exam_type", c.FormValue("exam_type"))
	}
	req := service.UploadExamReq{
		Pages:      pages,
		Title:      optFormValue(c, "title"),
		Grade:      grade,
		ExamType:   examType,
		ExamDate:   optFormValue(c, "exam_date"),
		Summary:    optFormValue(c, "summary"),
		UploadedBy: domain.UploadedByParent,
	}
	if v := optFormValue(c, "subject_id"); v != nil {
		id, err := strconv.ParseInt(*v, 10, 64)
		if err != nil || id <= 0 {
			return fail(c, CodeValidation, "invalid subject_id", *v)
		}
		req.SubjectID = &id
	}
	aud := httpmw.AudienceFromCtx(c)
	if aud == httpmw.AudienceKid {
		req.UploadedBy = domain.UploadedByKid
		kidID := httpmw.KidIDFromCtx(c)
		if kidID > 0 {
			req.KidID = &kidID
		}
	} else if v := optFormValue(c, "kid_id"); v != nil {
		id, err := strconv.ParseInt(*v, 10, 64)
		if err != nil || id <= 0 {
			return fail(c, CodeValidation, "invalid kid_id", *v)
		}
		req.KidID = &id
	}

	exam, _, err := h.svc.Upload(c.Request().Context(), req)
	if err != nil {
		return mapExamError(c, err)
	}
	return ok(c, dto.NewUploadExamResponse(exam))
}

// Check headers now, then reopen each multipart file only for its own conversion.
//
// The failure response is written here; the returned error is only a signal
// (fail writes the response and reports success as nil, so it cannot double
// as the signal).
func readUploadFile(c *echo.Context, fh *multipart.FileHeader) (service.PageFile, error) {
	src, err := fh.Open()
	if err != nil {
		_ = fail(c, CodeInvalidBody, "cannot open uploaded file", err.Error())
		return service.PageFile{}, err
	}
	defer func() { _ = src.Close() }()
	if err := rejectOversizedImage(src); err != nil {
		_ = fail(c, CodeValidation, "image too large", err.Error())
		return service.PageFile{}, err
	}
	return service.PageFile{
		Open:     func() (io.ReadCloser, error) { return fh.Open() },
		FileName: fh.Filename, FileSize: fh.Size,
	}, nil
}

// rejectOversizedImage reads the image header via DecodeConfig (cheap, no full
// decode) and rejects images over storage's dimension/pixel caps with a
// descriptive error. It rewinds the reader to the start afterwards so the
// caller can still consume the full stream (multipart.File supports Seek).
//
// DecodeConfig ignores EXIF orientation: the raw pixel dimensions decide the
// long edge, and rotation never changes the long edge, so no EXIF lookup is
// needed here. A DecodeConfig failure (corrupt header, oversized fake payload)
// returns nil: the downstream pipeline owns the file-type/size error semantics
// (too-large -> CodeFileTooLarge, non-image -> decode error), so this guard only
// rejects images it can positively identify as over-sized.
func rejectOversizedImage(r io.ReadSeeker) error {
	cfg, _, err := image.DecodeConfig(r)
	if err != nil {
		if _, sErr := r.Seek(0, io.SeekStart); sErr != nil {
			return fmt.Errorf("rewind upload: %w", sErr)
		}
		return nil
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind upload: %w", err)
	}
	return storage.ValidateImageDimensions(cfg.Width, cfg.Height)
}
