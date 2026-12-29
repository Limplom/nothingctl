package firmware

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Limplom/nothingctl/internal/models"
)

// fakeTools puts adb and fastboot stand-ins in PATH. The bootloader reports
// only the partitions in known. Every fastboot call is appended to the log.
func fakeTools(t *testing.T, known string) (log string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	dir := t.TempDir()
	log = filepath.Join(dir, "log")
	fastboot := `#!/bin/sh
echo "$*" >> "` + log + `"
case "$*" in
devices*) echo "SER	fastboot" ;;
*"getvar partition-size:"*)
  p=${4#partition-size:}
  case " ` + known + ` " in
  *" ${p%_?} "*) echo "partition-size:$p: 800000" >&2 ;;
  *) echo "getvar:partition-size:$p FAILED (remote: 'unknown')" >&2; exit 1 ;;
  esac ;;
esac
`
	for name, body := range map[string]string{"adb": "#!/bin/sh\nexit 0\n", "fastboot": fastboot} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func runFlash(t *testing.T, known string) (string, error) {
	t.Helper()
	log := fakeTools(t, known)
	imgs := t.TempDir()
	for _, n := range []string{"lk", "modem", "boot", "init_boot"} {
		if err := os.WriteFile(ImgPath(imgs, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	target := models.BootTarget{Filename: "init_boot.img", PartitionBase: "init_boot"}
	err := flashAllPartitionsCtx(context.Background(), "SER", imgs, imgs, target, ImgPath(imgs, "init_boot"), true)
	data, readErr := os.ReadFile(log)
	if readErr != nil {
		t.Fatal(readErr)
	}
	return string(data), err
}

func TestFullFlashStopsBeforeWritingWhenPartitionMissing(t *testing.T) {
	calls, err := runFlash(t, "lk boot init_boot")
	if err == nil || !strings.Contains(err.Error(), "modem") {
		t.Fatalf("want an error naming modem, got %v", err)
	}
	if strings.Contains(calls, " flash ") {
		t.Fatalf("flashed despite a missing partition:\n%s", calls)
	}
	if !strings.Contains(calls, "reboot") {
		t.Fatalf("phone was left in the bootloader:\n%s", calls)
	}
}

func TestFullFlashWritesWhenAllPartitionsKnown(t *testing.T) {
	calls, err := runFlash(t, "lk modem boot init_boot")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"lk_a", "lk_b", "modem_a", "modem_b", "boot_a", "init_boot_b"} {
		if !strings.Contains(calls, "flash "+p+" ") {
			t.Errorf("%s was not flashed:\n%s", p, calls)
		}
	}
}
