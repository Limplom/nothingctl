package firmware

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func makeTarZst(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(zw)
	for name, data := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), zw.Close()); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// writeParts splits data into n files and returns their paths.
func writeParts(t *testing.T, dir string, data []byte, n int) []string {
	t.Helper()
	var paths []string
	for i := 0; i < n; i++ {
		p := filepath.Join(dir, fmt.Sprintf("x.tar.zst.%03d", i+1))
		if err := os.WriteFile(p, data[i*len(data)/n:(i+1)*len(data)/n], 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	return paths
}

func TestExtractTarZstSplit(t *testing.T) {
	src, parent := t.TempDir(), t.TempDir()
	dest := filepath.Join(parent, "out")
	if err := os.Mkdir(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	data := makeTarZst(t, map[string]string{
		"system.img": "sys", "./sub/vendor.img": "ven", "../../evil.img": "evil", "notice.txt": "hi",
	})
	if err := extractTarZst(context.Background(), writeParts(t, src, data, 3), dest); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"system": "sys", "vendor": "ven", "evil": "evil"} {
		if got, err := os.ReadFile(ImgPath(dest, name)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
	if entries, _ := os.ReadDir(dest); len(entries) != 3 {
		t.Errorf("unexpected files in dest: %v", entries)
	}
	if entries, _ := os.ReadDir(parent); len(entries) != 1 {
		t.Errorf("files escaped dest: %v", entries)
	}
}

// nothing_archive stores images with large empty areas as GNU sparse entries.
func TestExtractTarZstSparse(t *testing.T) {
	src, dest := t.TempDir(), t.TempDir()
	want := make([]byte, 4<<20)
	copy(want[2<<20:], "payload")
	f, err := os.Create(filepath.Join(src, "boot.img"))
	if err != nil {
		t.Fatal(err)
	}
	_, werr := f.WriteAt([]byte("payload"), 2<<20)
	if err := errors.Join(werr, f.Truncate(int64(len(want))), f.Close()); err != nil {
		t.Fatal(err)
	}
	raw, err := exec.Command("tar", "--format=gnu", "--sparse", "-C", src, "-cf", "-", "boot.img").Output()
	if err != nil {
		t.Skip("GNU tar not available")
	}
	if raw[156] != tar.TypeGNUSparse {
		t.Skip("file system does not support sparse files")
	}
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	_, werr = zw.Write(raw)
	if err := errors.Join(werr, zw.Close()); err != nil {
		t.Fatal(err)
	}
	if err := extractTarZst(context.Background(), writeParts(t, src, buf.Bytes(), 1), dest); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(ImgPath(dest, "boot")); err != nil || !bytes.Equal(got, want) {
		t.Errorf("sparse image not restored correctly (%d bytes, %v)", len(got), err)
	}
}

func TestExtractTarZstTruncated(t *testing.T) {
	src, dest := t.TempDir(), t.TempDir()
	data := makeTarZst(t, map[string]string{"system.img": strings.Repeat("0123456789", 1000)})
	if err := extractTarZst(context.Background(), writeParts(t, src, data[:len(data)/2], 1), dest); err == nil {
		t.Fatal("truncated archive must fail")
	}
	if entries, _ := os.ReadDir(dest); len(entries) != 0 {
		t.Errorf("truncated archive left files behind: %v", entries)
	}
}

func TestFindArchive(t *testing.T) {
	mk := func(names ...string) (out []releaseAsset) {
		for _, n := range names {
			out = append(out, releaseAsset{name: n})
		}
		return
	}
	tests := []struct {
		stem   string
		assets []releaseAsset
		want   []releaseAsset
	}{
		{"-image-boot", mk("G-image-boot.tar.zst", "G-hash.sha256"), mk("G-image-boot.tar.zst")},
		{"-image-boot", mk("G-image-boot.7z"), mk("G-image-boot.7z")},
		{"-image-logical", mk("G-image-logical.tar.zst.002", "G-image-logical.tar.zst.001"),
			mk("G-image-logical.tar.zst.001", "G-image-logical.tar.zst.002")},
		{"-image-logical", mk("G-image-logical.7z.001"), mk("G-image-logical.7z.001")},
		{"-image-logical", mk("G-image-boot.7z"), nil},
	}
	for _, tt := range tests {
		got, err := findArchive(tt.assets, tt.stem)
		if !reflect.DeepEqual(got, tt.want) || (err != nil) != (tt.want == nil) {
			t.Errorf("findArchive(%v) = %v, %v; want %v", tt.assets, got, err, tt.want)
		}
	}
}

func TestParseHashesAndVerify(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(ImgPath(dir, "boot"), []byte("boot"), 0o644); err != nil {
		t.Fatal(err)
	}
	good := fmt.Sprintf("%x", sha256.Sum256([]byte("boot")))
	hashes, err := parseHashes(strings.NewReader("# header line\n\n" + good + " *./boot.img\n" + good + " *lk.img\n"))
	if err != nil || len(hashes) != 2 {
		t.Fatalf("parseHashes = %v, %v", hashes, err)
	}
	ctx := context.Background()
	if err := verifyImages(ctx, dir, []string{"boot"}, hashes); err != nil {
		t.Error(err)
	}
	if err := verifyImages(ctx, dir, []string{"boot", "lk"}, hashes); err == nil {
		t.Error("missing image must fail")
	}
	hashes["boot"] = strings.Repeat("0", 64)
	if err := verifyImages(ctx, dir, []string{"boot"}, hashes); err == nil {
		t.Error("wrong checksum must fail")
	}
}

// Every image of the Galaxian C5.0-261215-1801 release must be flashed.
func TestCheckReleaseGalaxian(t *testing.T) {
	hashes := map[string]string{}
	for _, n := range strings.Fields(`apusys boot ccu connsys_bt connsys_gnss connsys_wifi dpm dtbo
		gpueb gz init_boot lk logo mcf_ota mcupm modem odm odm_dlkm pi_img preloader_raw product scp
		spmfw sspm system system_dlkm system_ext tee vbmeta vbmeta_system vbmeta_vendor vcp vendor
		vendor_boot vendor_dlkm`) {
		hashes[n] = "x"
	}
	required, unknown := checkRelease(hashes, false)
	if len(required) != len(hashes) || len(unknown) != 0 {
		t.Errorf("required %d of %d, unknown %v", len(required), len(hashes), unknown)
	}
	required, unknown = checkRelease(hashes, true)
	if len(required) != len(hashes)-len(logicalPartitions) || len(unknown) != 0 {
		t.Errorf("skipLogical: required %d, unknown %v", len(required), unknown)
	}
	hashes["newpart"] = "x"
	if _, unknown = checkRelease(hashes, false); !reflect.DeepEqual(unknown, []string{"newpart"}) {
		t.Errorf("unknown = %v", unknown)
	}
}

func TestCalibrationPartitionsNeverFlashed(t *testing.T) {
	for _, list := range [][]string{firmwarePartitions, bootPartitions, logicalPartitions} {
		for _, p := range list {
			switch p {
			case "persist", "nvram", "nvdata", "nvcfg", "proinfo", "factory", "seccfg", "modemst1", "modemst2":
				t.Errorf("%s must not be flashed", p)
			}
		}
	}
}
