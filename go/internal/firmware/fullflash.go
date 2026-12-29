package firmware

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Limplom/nothingctl/internal/adb"
	"github.com/Limplom/nothingctl/internal/arb"
	"github.com/Limplom/nothingctl/internal/backup"
	"github.com/Limplom/nothingctl/internal/history"
	"github.com/Limplom/nothingctl/internal/models"
)

// BootPatchFunc is a function that patches a boot image for root preservation.
// It receives the ADB serial and the local path to the stock boot image, and
// returns the local path of the patched image. Pass nil to skip patching.
type BootPatchFunc func(serial, localImg string) (string, error)

// readDeviceProps fetches display model name and current firmware version from
// the connected device. If codename is empty it is also resolved from the device.
func readDeviceProps(serial, codename string) (model, currentVersion, resolvedCodename string) {
	model = adb.Prop(serial, "ro.product.model")
	currentVersion = adb.Prop(serial, "ro.build.display.id")

	// Fall back to prop if codename is empty.
	resolvedCodename = codename
	if resolvedCodename == "" {
		resolvedCodename = adb.Prop(serial, "ro.product.device")
	}
	return
}

// printFlashBanner prints the pre-flash summary and returns true if the user
// confirms they want to proceed. If assumeYes is true, the interactive
// confirmation is skipped and the function returns true unconditionally.
func printFlashBanner(model, currentVersion, latestTag string, patchBoot BootPatchFunc, skipLogical, assumeYes bool) bool {
	// 7. Print current vs latest.
	fmt.Printf("  Current : %s\n", func() string {
		if currentVersion == "" {
			return "unknown"
		}
		return currentVersion
	}())
	fmt.Printf("  Latest  : %s\n", latestTag)

	// 8. Indicate patching mode.
	if patchBoot != nil {
		fmt.Println("  Root    : detected (boot will be patched with Magisk)")
	} else {
		fmt.Println("  Root    : not detected (stock boot will be flashed)")
	}

	// 10. Confirm size warning if !skipLogical.
	if !skipLogical {
		fmt.Println("\n  WARNING: ~4.2 GB download required for logical partitions.")
	}

	// 11. Confirmation prompt (skipped under --yes).
	if assumeYes {
		fmt.Println("  Auto-confirmed via --yes flag.")
		return true
	}
	return adb.Confirm("This replaces ALL firmware partitions. Continue?")
}

// downloadFlashArchivesCtx downloads the boot, firmware, and optional logical
// archives for the given release into baseDir. Returns the firmware/logical
// extract directory, the boot images directory, and the detected boot target.
// The request is bound to ctx so callers can cancel or time-out the operation.
func downloadFlashArchivesCtx(
	ctx context.Context,
	release map[string]any,
	serial, codename, baseDir, latestTag string,
	forceDownload, skipLogical bool,
) (destDir, bootDir string, bootTarget models.BootTarget, err error) {
	// Extract destination directory: baseDir/<codename>/<tag>
	destDir = filepath.Join(baseDir, codename, latestTag)

	// 13. Download boot archive (image-boot) via ResolveFirmwareCtx.
	fmt.Println("\nResolving boot images...")
	fw, fwErr := ResolveFirmwareCtx(ctx, serial, codename, baseDir, forceDownload)
	if fwErr != nil {
		err = fwErr
		return
	}
	bootDir = fw.ExtractedDir
	bootTarget = fw.BootTarget

	// 14. Download firmware archive.
	fmt.Println("\nDownloading firmware archive...")
	firmwareExtractDir := destDir
	if dlErr := DownloadFirmwareArchiveCtx(ctx, release, firmwareExtractDir, forceDownload); dlErr != nil {
		err = fmt.Errorf("firmware archive download failed: %w", dlErr)
		return
	}

	// 15. Download logical archive if not skipping.
	logicalExtractDir := destDir
	if !skipLogical {
		fmt.Println("\nDownloading logical partition archive (~4 GB)...")
		if dlErr := DownloadLogicalArchiveCtx(ctx, release, logicalExtractDir, forceDownload); dlErr != nil {
			err = fmt.Errorf("logical archive download failed: %w", dlErr)
			return
		}
	}
	return
}

// downloadFlashArchives is a convenience shim around downloadFlashArchivesCtx
// that uses context.Background().
func downloadFlashArchives(
	release map[string]any,
	serial, codename, baseDir, latestTag string,
	forceDownload, skipLogical bool,
) (destDir, bootDir string, bootTarget models.BootTarget, err error) {
	return downloadFlashArchivesCtx(context.Background(), release, serial, codename, baseDir, latestTag, forceDownload, skipLogical)
}

// patchBootIfNeeded runs the boot patch function if provided, returning the
// path to the image that should be flashed (patched or stock).
func patchBootIfNeeded(serial, bootDir string, bootTarget models.BootTarget, patchBoot BootPatchFunc) (imgToFlash string, err error) {
	// bootTarget.Filename is e.g. "init_boot.img"; strip the extension for ImgPath.
	bootTargetBase := strings.TrimSuffix(bootTarget.Filename, ".img")
	var patchedBootPath string
	if patchBoot != nil {
		bootImg := ImgPath(bootDir, bootTargetBase)
		patchedBootPath, err = patchBoot(serial, bootImg)
		if err != nil {
			err = fmt.Errorf("Magisk patch failed: %w", err)
			return
		}
		fmt.Printf("  Patched image: %s\n", filepath.Base(patchedBootPath))
	}

	// Determine which image to flash.
	imgToFlash = ImgPath(bootDir, bootTargetBase)
	if patchedBootPath != "" {
		imgToFlash = patchedBootPath
	}
	return
}

// verifyRelease makes sure every image of the release is present, intact and
// known to this tool before anything is written to the device.
func verifyRelease(ctx context.Context, release map[string]any, destDir string, skipLogical, assumeYes bool) error {
	hashes, err := fetchHashes(ctx, releaseAssets(release), destDir)
	if err != nil {
		return err
	}
	if hashes == nil {
		fmt.Println("  WARNING: release has no SHA-256 list — images not verified.")
		if !assumeYes && !adb.Confirm("Flash unverified images?") {
			return fmt.Errorf("cancelled by user")
		}
		return nil
	}
	required, unknown := checkRelease(hashes, skipLogical)
	if err := verifyImages(ctx, destDir, required, hashes); err != nil {
		return err
	}
	if len(unknown) > 0 {
		fmt.Printf("  WARNING: this tool does not flash: %s\n", strings.Join(unknown, ", "))
		fmt.Println("           They would stay on the old version (mixed firmware).")
		if !assumeYes && !adb.Confirm("Continue anyway?") {
			return fmt.Errorf("cancelled by user")
		}
	}
	return nil
}

// checkFlashable asks the bootloader for every partition that is about to be
// flashed and fails if it does not report one of them. Flashing only the rest
// would leave the device on a mix of old and new firmware.
func checkFlashable(ctx context.Context, fbSerial string, parts []string) error {
	var missing []string
	for _, part := range parts {
		for _, slot := range []string{"_a", "_b"} {
			ok, err := bootloaderHasPartition(ctx, fbSerial, part+slot)
			if err != nil {
				return err
			}
			if !ok {
				missing = append(missing, part)
				break
			}
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("bootloader does not report these partitions: %s\n"+
			"  Flashing the rest would mix old and new firmware. Use the official OTA instead",
			strings.Join(missing, ", "))
	}
	return nil
}

// bootloaderHasPartition reports whether the bootloader knows the size of the
// partition. A query that hangs is an error, not a missing partition.
func bootloaderHasPartition(ctx context.Context, fbSerial, partition string) (bool, error) {
	qctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	variable := "partition-size:" + partition
	out, err := adb.FastbootRunCtx(qctx, fbSerial, []string{"getvar", variable})
	if qctx.Err() != nil {
		return false, fmt.Errorf("bootloader did not answer the query for %s: %w", partition, qctx.Err())
	}
	if err != nil {
		if strings.Contains(strings.ToLower(out), "remote:") {
			return false, nil
		}
		return false, err
	}
	_, value, found := strings.Cut(out, variable+":")
	if !found {
		return false, nil
	}
	value, _, _ = strings.Cut(value, "\n")
	size, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(value)), "0x"), 16, 64)
	return err == nil && size > 0, nil
}

// flashAllPartitionsCtx flashes all partitions from the extracted archives.
// The device must already be in ADB mode before calling (it will reboot to
// bootloader internally). ctx is checked before each fastboot flash call so
// that a cancellation cannot leave a partition half-flashed. Returns an error
// on any flash failure or context cancellation.
func flashAllPartitionsCtx(ctx context.Context, serial, destDir, bootDir string, bootTarget models.BootTarget, bootImgToFlash string, skipLogical bool) error {
	// 17. Reboot to bootloader.
	if err := adb.RebootToBootloaderCtx(ctx, serial); err != nil {
		return err
	}
	// Resolve fastboot-mode serial — on some devices (e.g. Phone 1) the
	// bootloader reports an SoC-derived hash that differs from the ADB serial.
	fbSerial := adb.ResolveFastbootSerial(serial)
	if fbSerial != serial {
		fmt.Printf("  Fastboot serial: %s (differs from ADB serial %s)\n", fbSerial, serial)
	}

	// Nothing is written unless every partition can be.
	firmwareExtractDir := destDir
	firmwareParts := ScanAvailableImages(firmwareExtractDir, firmwarePartitions)
	toCheck := append([]string{bootTarget.PartitionBase}, firmwareParts...)
	toCheck = append(toCheck, ScanAvailableImages(bootDir, bootPartitions)...)
	fmt.Println("\n  Checking that the bootloader can flash every partition...")
	if err := checkFlashable(ctx, fbSerial, toCheck); err != nil {
		fmt.Println("  Nothing was flashed. Rebooting to system...")
		if rebootErr := adb.FastbootRebootCtx(ctx, fbSerial); rebootErr != nil {
			fmt.Printf("  WARNING: reboot failed: %v\n", rebootErr)
		}
		return err
	}

	// 18. Flash firmware partitions.
	fmt.Println("\n  Flashing firmware partitions...")
	for _, part := range firmwareParts {
		fmt.Printf("    %s...", part)
		// Flash both A/B slots with ctx.Err() guard before each slot.
		for _, slot := range []string{"_a", "_b"} {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := adb.FastbootFlashCtx(ctx, fbSerial, part+slot, ImgPath(firmwareExtractDir, part)); err != nil {
				return err
			}
		}
		fmt.Println(" OK")
	}

	// 19. Flash boot partitions (excluding the main boot target handled separately).
	fmt.Println("\n  Flashing boot partitions...")
	for _, part := range ScanAvailableImages(bootDir, bootPartitions) {
		// Skip the boot target partition here; it is handled with Magisk in step 20.
		if part == bootTarget.PartitionBase {
			continue
		}
		fmt.Printf("    %s...", part)
		for _, slot := range []string{"_a", "_b"} {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := adb.FastbootFlashCtx(ctx, fbSerial, part+slot, ImgPath(bootDir, part)); err != nil {
				return err
			}
		}
		fmt.Println(" OK")
	}

	// 20. Flash init_boot (patched or stock).
	if bootImgToFlash == ImgPath(bootDir, strings.TrimSuffix(bootTarget.Filename, ".img")) {
		fmt.Printf("\n  Flashing stock %s...\n", bootTarget.Filename)
	} else {
		fmt.Printf("\n  Flashing patched %s (root preserved)...\n", bootTarget.Filename)
	}
	for _, slot := range []string{"_a", "_b"} {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := adb.FastbootFlashCtx(ctx, fbSerial, bootTarget.PartitionBase+slot, bootImgToFlash); err != nil {
			return err
		}
	}

	// 21. Flash logical partitions if not skipping.
	logicalExtractDir := destDir
	if !skipLogical {
		if err := adb.RebootToFastbootdCtx(ctx, fbSerial); err != nil {
			return err
		}
		fmt.Println("\n  Flashing logical partitions (fastbootd)...")
		for _, part := range ScanAvailableImages(logicalExtractDir, logicalPartitions) {
			fmt.Printf("    %s...", part)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := adb.FastbootFlashCtx(ctx, fbSerial, part, ImgPath(logicalExtractDir, part)); err != nil {
				return err
			}
			fmt.Println(" OK")
		}
		if err := adb.RebootToBootloaderFromFastbootdCtx(ctx, fbSerial); err != nil {
			return err
		}
	}

	// 22. Reboot to system.
	fmt.Println("\nRebooting to system...")
	if err := adb.FastbootRebootCtx(ctx, fbSerial); err != nil {
		fmt.Printf("  WARNING: reboot failed: %v\n", err)
	}
	return nil
}

// flashAllPartitions is a convenience shim around flashAllPartitionsCtx that
// uses context.Background().
func flashAllPartitions(serial, destDir, bootDir string, bootTarget models.BootTarget, bootImgToFlash string, skipLogical bool) error {
	return flashAllPartitionsCtx(context.Background(), serial, destDir, bootDir, bootTarget, bootImgToFlash, skipLogical)
}

// ActionFullFlashCtx is like ActionFullFlash but respects ctx for cancellation
// of downloads and flash operations. Use signal.NotifyContext to wire Ctrl+C.
// If assumeYes is true, the interactive confirmation prompt is skipped (for
// non-interactive use under --yes). If noBackup is true, the pre-flash
// partition backup is skipped (otherwise it runs when root is available).
func ActionFullFlashCtx(ctx context.Context, serial, codename, baseDir string, forceDownload, skipLogical, assumeYes, noBackup bool, patchBoot BootPatchFunc) error {
	// 1–2. Get model, current firmware, and resolved codename from device.
	model, currentVersion, codename := readDeviceProps(serial, codename)

	// 4. Print banner.
	fmt.Printf("\n  Full Flash — %s (%s)\n\n", model, codename)

	// 5–6. Fetch latest release from nothing_archive.
	latest, latestTag, err := FetchLatestReleaseCtx(ctx, codename)
	if err != nil {
		return err
	}

	if !printFlashBanner(model, currentVersion, latestTag, patchBoot, skipLogical, assumeYes) {
		return fmt.Errorf("cancelled by user")
	}

	destDir, bootDir, bootTarget, err := downloadFlashArchivesCtx(ctx, latest, serial, codename, baseDir, latestTag, forceDownload, skipLogical)
	if err != nil {
		return err
	}

	fmt.Println("\nVerifying images...")
	if err := verifyRelease(ctx, latest, destDir, skipLogical, assumeYes); err != nil {
		return err
	}

	fmt.Println("\nAnti-Rollback Protection check:")
	if err := arb.CheckARB(serial, bootDir); err != nil {
		return err
	}

	bootImgToFlash, err := patchBootIfNeeded(serial, bootDir, bootTarget, patchBoot)
	if err != nil {
		return err
	}

	// Auto-backup before flash, unless --no-backup. Skips with a warning if no
	// root is available (dd needs su). patchBoot != nil is a proxy for hasRoot
	// because the caller only wires the patcher when root was detected.
	if !noBackup {
		if patchBoot != nil {
			fmt.Println("\nAuto-backup before flash (use --no-backup to skip)...")
			deviceDir := filepath.Join(baseDir, codename)
			label := "pre_full_flash_" + latestTag
			if backupErr := backup.ActionBackupWithLabelCtx(ctx, serial, deviceDir, label); backupErr != nil {
				fmt.Printf("  WARNING: backup failed: %v\n", backupErr)
			}
		} else {
			fmt.Println("\nWARNING: Root not available — skipping auto-backup.")
			fmt.Println("         Run with --no-backup to suppress this warning.")
		}
	}

	if err := flashAllPartitionsCtx(ctx, serial, destDir, bootDir, bootTarget, bootImgToFlash, skipLogical); err != nil {
		return err
	}

	// 23. Log to flash history so the operation appears in `nothingctl history`.
	_ = history.LogFlash(baseDir, map[string]any{
		"operation": "full-flash",
		"version":   latestTag,
		"serial":    serial,
		"arb_index": nil,
	})

	// 24. Print success summary.
	fmt.Printf("\n[OK] Full flash complete. Device is now on %s.\n", latestTag)
	if patchBoot != nil {
		fmt.Println("     Root (Magisk) preserved on both slots.")
	}
	return nil
}
