package firmware

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"

	nterrors "github.com/Limplom/nothingctl/internal/errors"
)

// archiveExts lists the archive formats used by nothing_archive, newest first.
// Releases up to mid-2026 ship .7z, later ones .tar.zst.
var archiveExts = []string{".tar.zst", ".7z"}

// releaseAsset is one downloadable file of a GitHub release.
type releaseAsset struct {
	name, url string
	size      int64
}

// releaseAssets converts the raw "assets" array of a release.
func releaseAssets(release map[string]any) []releaseAsset {
	raw, _ := release["assets"].([]any)
	var out []releaseAsset
	for _, a := range raw {
		m, ok := a.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		url, _ := m["browser_download_url"].(string)
		size, _ := m["size"].(float64)
		out = append(out, releaseAsset{name: name, url: url, size: int64(size)})
	}
	return out
}

// findArchive returns the files that make up the archive called stem (e.g.
// "-image-boot"): either a single file or all .001/.002/... parts in order.
func findArchive(assets []releaseAsset, stem string) ([]releaseAsset, error) {
	bySuffix := func(suffix string) (releaseAsset, bool) {
		for _, a := range assets {
			if strings.HasSuffix(a.name, suffix) {
				return a, true
			}
		}
		return releaseAsset{}, false
	}
	for _, ext := range archiveExts {
		if a, ok := bySuffix(stem + ext); ok {
			return []releaseAsset{a}, nil
		}
		var parts []releaseAsset
		for i := 1; ; i++ {
			a, ok := bySuffix(fmt.Sprintf("%s%s.%03d", stem, ext, i))
			if !ok {
				break
			}
			parts = append(parts, a)
		}
		if len(parts) > 0 {
			return parts, nil
		}
	}
	return nil, nterrors.FirmwareError(fmt.Sprintf(
		"no %s archive (%s) in release.", strings.TrimPrefix(stem, "-"), strings.Join(archiveExts, " / ")))
}

// fetchArchive downloads the archive called stem into destDir, extracts it and
// removes the downloaded files. A file already on disk with the expected size
// is reused.
func fetchArchive(ctx context.Context, assets []releaseAsset, stem, destDir string, force bool) error {
	parts, err := findArchive(assets, stem)
	if err != nil {
		return err
	}
	paths := make([]string, len(parts))
	for i, p := range parts {
		paths[i] = filepath.Join(destDir, p.name)
		if st, err := os.Stat(paths[i]); err == nil && !force && p.size > 0 && st.Size() == p.size {
			fmt.Printf("  %s already downloaded.\n", p.name)
			continue
		}
		fmt.Printf("  Downloading %s (%d MB)...\n", p.name, p.size/1024/1024)
		if err := DownloadFileCtx(ctx, p.url, paths[i], nil); err != nil {
			return err
		}
	}

	fmt.Printf("  Extracting %s...\n", parts[0].name)
	if strings.Contains(parts[0].name, ".tar.zst") {
		err = extractTarZst(ctx, paths, destDir)
	} else {
		// 7z finds the remaining parts of a split archive itself.
		err = Extract7z(paths[0], destDir)
	}
	if err != nil {
		return err
	}
	for _, p := range paths {
		if rmErr := os.Remove(p); rmErr != nil {
			fmt.Fprintf(os.Stderr, "WARNING: could not remove %s: %v\n", p, rmErr)
		}
	}
	return nil
}

// extractTarZst unpacks the .img files of a (possibly split) .tar.zst archive
// flat into destDir. Images appear under their final name only once complete,
// so an interrupted run never leaves a truncated .img behind.
func extractTarZst(ctx context.Context, parts []string, destDir string) error {
	fail := func(err error) error {
		return nterrors.FirmwareError("extracting " + filepath.Base(parts[0]) + ": " + err.Error())
	}
	readers := make([]io.Reader, 0, len(parts))
	for _, p := range parts {
		f, err := os.Open(p)
		if err != nil {
			return fail(err)
		}
		defer f.Close()
		readers = append(readers, f)
	}
	zr, err := zstd.NewReader(io.MultiReader(readers...), zstd.WithDecoderMaxWindow(1<<31))
	if err != nil {
		return fail(err)
	}
	defer zr.Close()

	count := 0
	tr := tar.NewReader(zr)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fail(err)
		}
		// path.Base drops any directory, so entries cannot escape destDir.
		name := path.Base(strings.ReplaceAll(hdr.Name, `\`, "/"))
		// Images with large empty areas are stored as GNU sparse entries; the
		// tar reader fills the holes with zeros.
		isFile := hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeGNUSparse
		if !isFile || !strings.HasSuffix(name, ".img") {
			continue
		}
		if err := writeAtomic(filepath.Join(destDir, name), tr); err != nil {
			return fail(err)
		}
		count++
	}
	if count == 0 {
		return fail(errors.New("archive contains no .img files"))
	}
	return nil
}

// writeAtomic copies r to dest via a temporary file next to it.
func writeAtomic(dest string, r io.Reader) error {
	tmp := dest + ".partial"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, dest)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}
