package firmware

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Limplom/nothingctl/internal/adb"
	nterrors "github.com/Limplom/nothingctl/internal/errors"
	"github.com/Limplom/nothingctl/internal/models"
)

const (
	nothingArchiveOwner = "spike0en"
	nothingArchiveRepo  = "nothing_archive"
	sdcardDownload      = "/sdcard/Download"
)

// ResolveFirmwareCtx checks the nothing_archive for the latest firmware for the
// given codename, downloads and extracts it if needed, and returns a populated
// FirmwareState with the path to the extracted directory. The request is bound
// to ctx so callers can cancel or time-out the operation.
//
// baseDir is the root storage directory (e.g. ~/.nothingctl). Firmware is
// cached under baseDir/<codename>/<tag>/. forceDownload re-downloads even when
// a cached copy exists.
func ResolveFirmwareCtx(ctx context.Context, serial, codename, baseDir string, forceDownload bool) (*models.FirmwareState, error) {
	// Read current build version from device.
	currentVersion, stderr, exitCode := adb.Run([]string{
		"adb", "-s", serial, "shell", "getprop ro.build.display.id",
	})
	currentVersion = strings.TrimSpace(currentVersion)
	if exitCode != 0 || currentVersion == "" {
		fmt.Fprintf(os.Stderr, "WARNING: could not read current firmware version from device (exit %d: %s)\n",
			exitCode, strings.TrimSpace(stderr))
	}

	fmt.Printf("  Codename: %s\n", codename)
	fmt.Printf("  Current : %s\n", func() string {
		if currentVersion == "" {
			return "unknown"
		}
		return currentVersion
	}())

	fmt.Println("\nChecking nothing_archive...")

	latest, latestTag, err := FetchLatestReleaseCtx(ctx, codename)
	if err != nil {
		return nil, nterrors.FirmwareError(err.Error())
	}
	fmt.Printf("  Latest  : %s\n", latestTag)

	// Determine whether an update is available.
	var currentTag string
	if currentVersion != "" {
		// Capitalize first letter to match Nothing Archive tag convention.
		upperCodename := strings.ToUpper(codename[:1]) + codename[1:]
		currentTag = upperCodename + "_" + currentVersion
	}
	isNewer := currentTag != latestTag
	if isNewer {
		fmt.Println("  Status  : UPDATE AVAILABLE")
	} else {
		fmt.Println("  Status  : up to date")
	}

	destDir := filepath.Join(baseDir, codename, latestTag)
	initBootPath := filepath.Join(destDir, "init_boot.img")
	bootPath := filepath.Join(destDir, "boot.img")

	_, errInit := os.Stat(initBootPath)
	_, errBoot := os.Stat(bootPath)
	cached := errInit == nil || errBoot == nil

	if cached && !forceDownload {
		fmt.Printf("  Cached  : %s\n", destDir)
	} else {
		assets := releaseAssets(latest)
		if err := fetchArchive(ctx, assets, "-image-boot", destDir, forceDownload); err != nil {
			return nil, err
		}
		hashes, err := fetchHashes(ctx, assets, destDir)
		if err != nil {
			return nil, err
		}
		if hashes == nil {
			fmt.Println("  WARNING: release has no SHA-256 list — images not verified.")
		} else {
			var names []string
			for _, n := range ScanAvailableImages(destDir, append([]string{"init_boot"}, bootPartitions...)) {
				if hashes[n] != "" {
					names = append(names, n)
				}
			}
			if err := verifyImages(ctx, destDir, names, hashes); err != nil {
				// Do not leave bad images behind as a "cached" download.
				for _, n := range names {
					os.Remove(ImgPath(destDir, n))
				}
				return nil, err
			}
		}
	}

	bootTarget, err := DetectBootTarget(destDir)
	if err != nil {
		return nil, err
	}

	isGKI2 := bootTarget == "init_boot.img"
	partBase := "boot"
	if isGKI2 {
		partBase = "init_boot"
	}

	return &models.FirmwareState{
		ExtractedDir: destDir,
		Version:      latestTag,
		IsNewer:      isNewer,
		BootTarget: models.BootTarget{
			Filename:      bootTarget,
			PartitionBase: partBase,
			IsGKI2:        isGKI2,
		},
	}, nil
}

// ResolveFirmware is a convenience shim around ResolveFirmwareCtx that uses
// context.Background().
func ResolveFirmware(serial, codename, baseDir string, forceDownload bool) (*models.FirmwareState, error) {
	return ResolveFirmwareCtx(context.Background(), serial, codename, baseDir, forceDownload)
}

// DownloadFirmwareArchiveCtx downloads and extracts the image-firmware archive
// of the given release into destDir. Skips if modem.img already exists.
// The request is bound to ctx so callers can cancel or time-out the operation.
func DownloadFirmwareArchiveCtx(ctx context.Context, release map[string]any, destDir string, force bool) error {
	if !force {
		if _, err := os.Stat(ImgPath(destDir, "modem")); err == nil {
			fmt.Println("  Firmware archive already extracted.")
			return nil
		}
	}
	return fetchArchive(ctx, releaseAssets(release), "-image-firmware", destDir, force)
}

// DownloadLogicalArchiveCtx downloads and extracts the split image-logical
// archive into destDir. Skips if system.img already exists.
// The request is bound to ctx so callers can cancel or time-out the operation.
func DownloadLogicalArchiveCtx(ctx context.Context, release map[string]any, destDir string, force bool) error {
	if !force {
		if _, err := os.Stat(ImgPath(destDir, "system")); err == nil {
			fmt.Println("  Logical archive already extracted.")
			return nil
		}
	}
	return fetchArchive(ctx, releaseAssets(release), "-image-logical", destDir, force)
}

// FindMagiskPatched finds the most-recently-created magisk_patched*.img on the
// device's sdcard download folder. Returns the device path or an error if none
// is found.
func FindMagiskPatched(serial string) (string, error) {
	stdout, _, _ := adb.Run([]string{
		"adb", "-s", serial, "shell",
		"ls -t " + sdcardDownload + "/magisk_patched*.img",
	})
	stdout = strings.TrimSpace(stdout)
	lines := strings.SplitN(stdout, "\n", 2)
	first := strings.TrimSpace(lines[0])
	if first == "" || strings.Contains(first, "No such") {
		return "", nterrors.FirmwareError(
			"no magisk_patched*.img found in " + sdcardDownload + ".\n" +
				"Patch the image in the Magisk app first.",
		)
	}
	return first, nil
}
