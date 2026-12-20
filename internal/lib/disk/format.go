package disk

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"

	"mvmctl/internal/lib/archive"
)

// DetectImageFormat detects container format from magic bytes. Returns "" if unknown.
func DetectImageFormat(path string) string {
	info, err := os.Stat(path)
	if err != nil || info.Size() == 0 {
		return ""
	}
	fileSize := info.Size()

	if IsQCOW2(path) {
		return "qcow2"
	}
	if IsVHD(path, fileSize) {
		return "vhd"
	}
	if IsVHDX(path) {
		return "vhdx"
	}
	if IsSquashFS(path) {
		return "squashfs"
	}
	if IsTar(path) {
		return "tar-rootfs"
	}
	if IsRaw(path, fileSize) {
		return "raw"
	}
	return ""
}

// IsQCOW2 checks if the file at path is a qcow2 image via magic bytes.
func IsQCOW2(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 4)
	if _, err := io.ReadFull(f, buf); err != nil {
		return false
	}
	return bytes.Equal(buf, []byte("QFI\xfb"))
}

// IsVHD checks if the file at path is a VHD image via footer cookie.
func IsVHD(path string, fileSize int64) bool {
	if fileSize < 512 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	f.Seek(fileSize-512, io.SeekStart)
	buf := make([]byte, 8)
	if _, err := io.ReadFull(f, buf); err != nil {
		return false
	}
	return bytes.Equal(buf, []byte("conectix"))
}

// IsVHDX checks if the file at path is a VHDX image via magic bytes.
func IsVHDX(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 8)
	if _, err := io.ReadFull(f, buf); err != nil {
		return false
	}
	return bytes.Equal(buf, []byte("vhdxfile"))
}

// IsSquashFS checks if the file at path is a squashfs image via magic bytes.
func IsSquashFS(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic uint32
	if err := binary.Read(f, binary.LittleEndian, &magic); err != nil {
		return false
	}
	return magic == 0x73717368
}

// IsTar checks if the file at path is a tar archive.
func IsTar(path string) bool {
	return archive.DetectFormat(path) == archive.FormatTar
}

// IsRaw checks if the file at path is a raw disk image.
// Returns false for files that are all-zeros or too small.
func IsRaw(path string, fileSize int64) bool {
	if fileSize < SectorSizeBytes || fileSize%SectorSizeBytes != 0 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	firstKB := make([]byte, 1024)
	if _, err := io.ReadFull(f, firstKB); err != nil {
		return false
	}
	allZeros := true
	for _, b := range firstKB {
		if b != 0 {
			allZeros = false
			break
		}
	}
	if allZeros {
		return false
	}
	if len(firstKB) > 512 && bytes.Equal(firstKB[510:512], []byte{0x55, 0xaa}) {
		return true
	}
	if len(firstKB) > 520 && bytes.Equal(firstKB[512:520], []byte("EFI PART")) {
		return true
	}
	return true
}

// ValidateQCOW2 validates a qcow2 image, checking magic, version, and virtual size.
func ValidateQCOW2(path string) error {
	if !IsQCOW2(path) {
		return fmt.Errorf("invalid qcow2 file: wrong magic number")
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open qcow2: %w", err)
	}
	defer f.Close()

	f.Read(make([]byte, 4))
	var version uint32
	if err := binary.Read(f, binary.BigEndian, &version); err != nil {
		return fmt.Errorf("read qcow2 version: %w", err)
	}
	if version != 2 && version != 3 {
		return fmt.Errorf("unsupported qcow2 version: %d (expected 2 or 3)", version)
	}

	f.Seek(24, io.SeekStart)
	var virtualSize uint64
	if err := binary.Read(f, binary.BigEndian, &virtualSize); err != nil {
		return fmt.Errorf("read qcow2 virtual size: %w", err)
	}
	if virtualSize == 0 {
		return fmt.Errorf("invalid qcow2 file: zero virtual size")
	}
	return nil
}

// ValidateVHD validates a VHD image, checking footer cookie, features, and disk type.
func ValidateVHD(path string, fileSize int64) error {
	if fileSize < 512 {
		return fmt.Errorf("invalid VHD file: too small")
	}
	if !IsVHD(path, fileSize) {
		return fmt.Errorf("invalid VHD file: missing conectix cookie")
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open VHD: %w", err)
	}
	defer f.Close()

	// Dynamic and differencing disks also have a leading footer. The VPC
	// converter may use it in preference to the trailing copy.
	var leading [64]byte
	if _, err := f.ReadAt(leading[:], 0); err != nil {
		return fmt.Errorf("read leading VHD footer: %w", err)
	}
	if string(leading[:8]) == "conectix" && binary.BigEndian.Uint32(leading[60:]) == 4 {
		return fmt.Errorf("differencing VHD images are unsupported")
	}
	footer := make([]byte, 512)
	if _, err := f.ReadAt(footer, fileSize-512); err != nil {
		return fmt.Errorf("read VHD footer: %w", err)
	}

	features := binary.BigEndian.Uint32(footer[8:12])
	if features&0x00000002 == 0 {
		return fmt.Errorf("invalid VHD file: reserved bit not set")
	}

	diskType := binary.BigEndian.Uint32(footer[60:64])
	if diskType == 4 {
		return fmt.Errorf("differencing VHD images are unsupported")
	}
	if diskType != 2 && diskType != 3 {
		return fmt.Errorf("invalid VHD file: unknown disk type %d", diskType)
	}
	return nil
}

// ValidateVHDX requires standalone file parameters in both region table copies.
func ValidateVHDX(path string, fileSize int64) error {
	if fileSize < 65536 {
		return fmt.Errorf("invalid VHDX file: too small")
	}
	if !IsVHDX(path) {
		return fmt.Errorf("invalid VHDX file: missing vhdxfile signature")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	for _, offset := range []int64{192 << 10, 256 << 10} {
		if err := validateVHDXRegion(f, offset, fileSize); err != nil {
			return err
		}
	}
	return nil
}

// MS-VHDX region and metadata entries both use 32-byte records and little-endian GUIDs.
func validateVHDXRegion(f io.ReaderAt, offset, size int64) error {
	const metadataGUID = "\x06\xa2\x7c\x8b\x90\x47\x9a\x4b\xb8\xfe\x57\x5f\x05\x0f\x88\x6e"
	var table [65536]byte
	if _, err := f.ReadAt(table[:], offset); err != nil {
		return err
	}
	count := binary.LittleEndian.Uint32(table[8:])
	if string(table[:4]) != "regi" || count > 2047 {
		return fmt.Errorf("invalid VHDX region table")
	}
	var metadata int64
	var length int64
	for i := 0; i < int(count); i++ {
		entry := table[16+i*32:]
		if string(entry[:16]) != metadataGUID {
			continue
		}
		if metadata != 0 {
			return fmt.Errorf("duplicate VHDX metadata region")
		}
		metadata = int64(binary.LittleEndian.Uint64(entry[16:]))
		length = int64(binary.LittleEndian.Uint32(entry[24:]))
		if metadata < 1<<20 || length < int64(len(table)) || metadata > size-length {
			return fmt.Errorf("invalid VHDX metadata bounds")
		}
	}
	if metadata == 0 {
		return fmt.Errorf("missing VHDX metadata region")
	}
	return validateVHDXParameters(f, metadata, length)
}

func validateVHDXParameters(f io.ReaderAt, metadata, length int64) error {
	const parametersGUID = "\x37\x67\xa1\xca\x36\xfa\x43\x4d\xb3\xb6\x33\xf0\xaa\x44\xe7\x6b"
	const parentGUID = "\x2d\x5f\xd3\xa8\x0b\xb3\x4d\x45\xab\xf7\xd3\xd8\x48\x34\xab\x0c"
	var table [65536]byte
	if _, err := f.ReadAt(table[:], metadata); err != nil {
		return err
	}
	count := binary.LittleEndian.Uint16(table[10:])
	if string(table[:8]) != "metadata" || count > 2047 {
		return fmt.Errorf("invalid VHDX metadata table")
	}
	found := false
	for i := 0; i < int(count); i++ {
		entry := table[32+i*32:]
		switch string(entry[:16]) {
		case parentGUID:
			return fmt.Errorf("VHDX parent locators are unsupported")
		case parametersGUID:
			offset := int64(binary.LittleEndian.Uint32(entry[16:]))
			var params [8]byte
			if found || binary.LittleEndian.Uint32(entry[20:]) != 8 || offset < int64(len(table)) || offset > length-8 {
				return fmt.Errorf("invalid VHDX file parameters")
			}
			if _, err := f.ReadAt(params[:], metadata+offset); err != nil {
				return err
			}
			const hasParent = 2
			if binary.LittleEndian.Uint32(params[4:])&hasParent != 0 {
				return fmt.Errorf("differencing VHDX images are unsupported")
			}
			found = true
		}
	}
	if !found {
		return fmt.Errorf("missing VHDX file parameters")
	}
	return nil
}

// ValidateRaw validates a raw disk image, checking size and non-zero header.
func ValidateRaw(path string, fileSize int64) error {
	if fileSize < SectorSizeBytes {
		return fmt.Errorf("invalid raw image: too small")
	}
	if !IsRaw(path, fileSize) {
		return fmt.Errorf("invalid raw image: file appears to be all zeros")
	}
	return nil
}

// ValidateSquashFS validates a squashfs image, checking magic and version.
func ValidateSquashFS(path string) error {
	if !IsSquashFS(path) {
		return fmt.Errorf("invalid squashfs file: wrong magic number")
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open squashfs: %w", err)
	}
	defer f.Close()

	f.Seek(28, io.SeekStart)
	var major uint16
	if err := binary.Read(f, binary.LittleEndian, &major); err != nil {
		return fmt.Errorf("read squashfs version: %w", err)
	}
	var minor uint16
	if err := binary.Read(f, binary.LittleEndian, &minor); err != nil {
		return fmt.Errorf("read squashfs version: %w", err)
	}
	if major != 4 {
		return fmt.Errorf("unsupported squashfs version: %d.%d (expected 4.x)", major, minor)
	}
	return nil
}

// ValidateTar validates a tar archive by reading all entries.
func ValidateTar(ctx context.Context, path string) error {
	return archive.Validate(ctx, path)
}
