package firmware

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	nterrors "github.com/Limplom/nothingctl/internal/errors"
)

const hashSuffix = "-hash.sha256"

// fetchHashes downloads the release's SHA-256 list and returns partition name
// -> digest. It returns nil without an error if the release has no such list
// (some old releases only carry MD5/SHA-1).
func fetchHashes(ctx context.Context, assets []releaseAsset, destDir string) (map[string]string, error) {
	for _, a := range assets {
		if !strings.HasSuffix(a.name, hashSuffix) {
			continue
		}
		dest := filepath.Join(destDir, a.name)
		if err := DownloadFileCtx(ctx, a.url, dest, nil); err != nil {
			return nil, err
		}
		f, err := os.Open(dest)
		if err != nil {
			return nil, nterrors.FirmwareError("reading hash list: " + err.Error())
		}
		defer f.Close()
		hashes, err := parseHashes(f)
		if err != nil {
			return nil, err
		}
		if len(hashes) == 0 {
			return nil, nterrors.FirmwareError("hash list " + a.name + " contains no images")
		}
		return hashes, nil
	}
	return nil, nil
}

// parseHashes reads sha256sum output ("<hex> *./boot.img"), ignoring comments.
func parseHashes(r io.Reader) (map[string]string, error) {
	hashes := make(map[string]string)
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) != 2 || len(fields[0]) != sha256.Size*2 {
			continue
		}
		if _, err := hex.DecodeString(fields[0]); err != nil {
			continue
		}
		name := path.Base(strings.TrimPrefix(fields[1], "*"))
		if strings.HasSuffix(name, ".img") {
			hashes[strings.TrimSuffix(name, ".img")] = strings.ToLower(fields[0])
		}
	}
	if err := sc.Err(); err != nil {
		return nil, nterrors.FirmwareError("reading hash list: " + err.Error())
	}
	return hashes, nil
}

// verifyImages checks each named image in dir against hashes. A missing file
// counts as a failure.
func verifyImages(ctx context.Context, dir string, names []string, hashes map[string]string) error {
	var bad []string
	for _, name := range names {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		f, err := os.Open(ImgPath(dir, name))
		if err != nil {
			bad = append(bad, name+" (missing)")
			continue
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		f.Close()
		if err != nil || hex.EncodeToString(h.Sum(nil)) != hashes[name] {
			bad = append(bad, name+" (checksum mismatch)")
		}
	}
	if len(bad) > 0 {
		return nterrors.FirmwareError(fmt.Sprintf(
			"firmware images failed verification: %s\n"+
				"Nothing was flashed. Re-run with --force-download.", strings.Join(bad, ", ")))
	}
	fmt.Printf("  SHA-256 verified: %d images OK\n", len(names))
	return nil
}

// checkRelease sorts the images of a release into those this tool flashes
// (required) and those it does not know (unknown). Logical partitions are left
// out when skipLogical is set.
func checkRelease(hashes map[string]string, skipLogical bool) (required, unknown []string) {
	known := make(map[string]bool)
	for _, list := range [][]string{firmwarePartitions, bootPartitions, {"init_boot"}} {
		for _, p := range list {
			known[p] = true
		}
	}
	logical := make(map[string]bool)
	for _, p := range logicalPartitions {
		logical[p] = true
	}
	for name := range hashes {
		switch {
		case known[name], logical[name] && !skipLogical:
			required = append(required, name)
		case !logical[name]:
			unknown = append(unknown, name)
		}
	}
	sort.Strings(required)
	sort.Strings(unknown)
	return required, unknown
}
