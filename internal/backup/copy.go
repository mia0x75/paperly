package backup

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"paperly/internal/domain"
	"paperly/internal/storage"
)

// Check cancellation between reads even when copying a single large file.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func verifyCopiedPage(ctx context.Context, root string, p domain.Page) error {
	path := p.FilePath
	if canonical, ok := storage.CanonicalPageRel(p.ExamID, p.PageIndex, path); ok {
		path = canonical
	}
	rel, ok := strings.CutPrefix(path, "assets/")
	name, err := filepath.Localize(rel)
	if !ok || err != nil {
		return fmt.Errorf("invalid page path %q", path)
	}
	f, err := os.OpenInRoot(root, name)
	if err != nil {
		return fmt.Errorf("open page %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, contextReader{ctx, f}); err != nil {
		return fmt.Errorf("read page %s: %w", path, err)
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != p.SHA256 {
		return fmt.Errorf("page %s: SHA-256 mismatch", path)
	}
	return nil
}

// Streaming rather than os.ReadFile: exam asset directories can hold whole
// volumes of images, and reading them all into memory is wasteful on a Box
// (small single-machine) host.
func copyFileBytes(ctx context.Context, src, dst string) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer func() { _ = in.Close() }()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, contextReader{ctx, in})
	if err != nil {
		_ = out.Close()
		return n, err
	}
	return n, out.Close()
}
