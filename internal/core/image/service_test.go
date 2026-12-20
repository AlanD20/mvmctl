package image

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/provisioner"
	"mvmctl/internal/lib/system"
)

func TestExtractVMRootfsImage_UnrecognizedWholeImagePreservesExport(t *testing.T) {
	// Rationale: Successful negative filesystem/partition probes previously moved the source,
	// preventing the root authority from releasing its exact independent export.
	cacheDir := setupHermeticCache(t)
	sourceDir := filepath.Join(cacheDir, "export")
	outputDir := filepath.Join(cacheDir, "images")
	require.NoError(t, os.Mkdir(sourceDir, 0700))
	require.NoError(t, os.Mkdir(outputDir, 0700))
	sourcePath := filepath.Join(sourceDir, "disk.raw")
	data := []byte("independent VM export bytes without a detected partition table\n")
	require.NoError(t, os.WriteFile(sourcePath, data, 0400))
	before, err := os.Stat(sourcePath)
	require.NoError(t, err)
	installVMJournalRunner(t, &vmJournalRunner{
		effect: func(_ context.Context, args []string, _ system.RunCmdOpts) (*system.RunResult, error) {
			switch args[0] {
			case "blkid":
				return &system.RunResult{ExitCode: 2}, nil // No recognized filesystem signature.
			case "sfdisk":
				return &system.RunResult{Stdout: `{"partitiontable":{"partitions":[]}}`}, nil
			case "cp":
				// Model the copy effect on real fixture bytes, not just successful mock wiring.
				content, readErr := os.ReadFile(args[len(args)-2])
				if readErr != nil {
					return &system.RunResult{ExitCode: 1}, readErr
				}
				if writeErr := os.WriteFile(args[len(args)-1], content, 0600); writeErr != nil {
					return &system.RunResult{ExitCode: 1}, writeErr
				}
				return &system.RunResult{}, nil
			default:
				return &system.RunResult{ExitCode: -1}, fmt.Errorf("unexpected export fixture command %q", args[0])
			}
		},
	})

	service := NewService(fakeRepo{})
	outputPath, err := service.ExtractVMRootfsImage(
		context.Background(), sourcePath, "test-image", outputDir, 0, nil, provisioner.ProvisionerLoopMount,
	)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(outputDir, "test-image.img"), outputPath)
	after, err := os.Stat(sourcePath)
	require.NoError(t, err, "the exact export path must remain available for root release")
	assert.True(t, os.SameFile(before, after), "extraction must retain the exported inode")
	assert.Equal(t, before.Mode(), after.Mode(), "extraction must retain the read-only export mode")
	outputInfo, err := os.Stat(outputPath)
	require.NoError(t, err)
	assert.False(t, os.SameFile(after, outputInfo), "the final image must have independent backing")

	for _, path := range []string{sourcePath, outputPath} {
		got, readErr := os.ReadFile(path)
		require.NoError(t, readErr)
		if diff := cmp.Diff(data, got); diff != "" {
			t.Errorf("%s content mismatch (-want +got):\n%s", path, diff)
		}
	}
}

// fakeRepo is a minimal in-memory implementation of Repository for tests that
// do not exercise persistence. It avoids a nil interface in NewService while
// keeping the service hermetic.
type fakeRepo struct{}

func (fakeRepo) RetireForPrune(
	context.Context, *model.ImageItem, bool, func(context.Context, *model.ImageItem) error,
) (bool, bool, error) {
	return false, false, nil
}

func (fakeRepo) SaveImported(context.Context, *model.ImageItem) (bool, error) {
	return false, fmt.Errorf("persistence is not supported by this service fixture")
}

func (fakeRepo) SaveResumedImport(context.Context, *model.ImageItem, string) error {
	return fmt.Errorf("persistence is not supported by this service fixture")
}

func (fakeRepo) SavePulled(context.Context, *model.ImageItem) (bool, error) {
	return false, fmt.Errorf("persistence is not supported by this service fixture")
}

func (fakeRepo) Get(_ context.Context, _ string) (*model.ImageItem, error) { return nil, nil }
func (fakeRepo) FindByPrefix(_ context.Context, _ string, _ ...bool) ([]*model.ImageItem, error) {
	return nil, nil
}
func (fakeRepo) GetByType(_ context.Context, _ string) (*model.ImageItem, error) { return nil, nil }
func (fakeRepo) GetByVersionAndType(_ context.Context, _, _ string) (*model.ImageItem, error) {
	return nil, nil
}
func (fakeRepo) GetByName(_ context.Context, _ string, _ ...bool) (*model.ImageItem, error) {
	return nil, nil
}
func (fakeRepo) Count(_ context.Context) (int, error)                            { return 0, nil }
func (fakeRepo) ListAll(_ context.Context) ([]*model.ImageItem, error)           { return nil, nil }
func (fakeRepo) Upsert(_ context.Context, _ *model.ImageItem) error              { return nil }
func (fakeRepo) SoftDelete(_ context.Context, _ string) error                    { return nil }
func (fakeRepo) Delete(_ context.Context, _ string) error                        { return nil }
func (fakeRepo) SetDefault(_ context.Context, _ string) error                    { return nil }
func (fakeRepo) GetDefault(_ context.Context) (*model.ImageItem, error)          { return nil, nil }
func (fakeRepo) UpdateManyIsPresent(_ context.Context, _ []string, _ bool) error { return nil }

func ptr(s string) *string { return &s }

// setupHermeticCache keeps the warm-image cache, image directory, and fakeroot
// scratch files under a per-test directory instead of host cache or temp paths.
func setupHermeticCache(t *testing.T) string {
	t.Helper()
	cacheDir := t.TempDir()
	t.Setenv(infra.EnvKey("CACHE_DIR"), cacheDir)
	t.Setenv(infra.EnvKey("TEMP_DIR"), cacheDir)
	t.Setenv(infra.EnvKey("WARM_POOL"), "disk")
	return cacheDir
}

// rawImageData returns deterministic, non-zero bytes for the test images.
func rawImageData() []byte {
	return []byte("concurrent ensure cached test content - mvmctl image.Service\n")
}

func expectedSHA256(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// writeZST writes rawData compressed with zstd to path.
func writeZST(t *testing.T, path string, rawData []byte) {
	t.Helper()
	f, err := os.Create(path)
	require.NoError(t, err, "create compressed image")
	defer f.Close()

	enc, err := zstd.NewWriter(f)
	require.NoError(t, err, "create zstd encoder")
	defer enc.Close()

	_, err = enc.Write(rawData)
	require.NoError(t, err, "write compressed data")
	require.NoError(t, enc.Close(), "close zstd encoder")
	require.NoError(t, f.Close(), "close compressed image file")
}

// concurrentEnsureCached races many goroutines against s.EnsureCached for the
// same image and returns every returned path.
func concurrentEnsureCached(t *testing.T, s *Service, image *model.ImageItem, workers int) []string {
	t.Helper()

	type result struct {
		paths []string
		err   error
	}

	results := make(chan result, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			paths, err := s.EnsureCached(context.Background(), []*model.ImageItem{image})
			results <- result{paths: paths, err: err}
		}()
	}
	wg.Wait()
	close(results)

	var allPaths []string
	for r := range results {
		require.NoError(t, r.err, "EnsureCached should not fail under concurrency")
		require.Len(t, r.paths, 1, "EnsureCached should return exactly one path")
		allPaths = append(allPaths, r.paths[0])
	}
	return allPaths
}

// assertCachedFile verifies that path exists and contains exactly rawData.
func assertCachedFile(t *testing.T, path string, rawData []byte) {
	t.Helper()

	info, err := os.Stat(path)
	require.NoError(t, err, "cached file should exist")
	require.Positive(t, info.Size(), "cached file should not be empty")

	got, err := os.ReadFile(path)
	require.NoError(t, err, "read cached file")
	require.Equal(t, rawData, got, "cached file contents should match expected bytes")
	require.Equal(t, expectedSHA256(rawData), expectedSHA256(got), "cached file SHA256 should match")
}

func TestEnsureCached_ConcurrentCompressed(t *testing.T) {
	setupHermeticCache(t)

	rawData := rawImageData()
	imageID := "test-concurrent-compressed"

	imagesDir := infra.GetImagesDir()
	compressedPath := filepath.Join(imagesDir, imageID+".zst")
	writeZST(t, compressedPath, rawData)

	// Path must have an extension so EnsureCached can replace it with .zst.
	image := &model.ImageItem{
		ID:               imageID,
		Path:             filepath.Join(imagesDir, imageID+".ext4"),
		FSType:           "ext4",
		CompressedFormat: ptr("zst"),
	}

	s := NewService(fakeRepo{})
	paths := concurrentEnsureCached(t, s, image, 50)

	first := paths[0]
	for i, p := range paths {
		require.Equal(t, first, p, "all goroutines should return the same cached path (goroutine %d)", i)
	}
	assertCachedFile(t, first, rawData)
}

func TestEnsureCached_ConcurrentUncompressed(t *testing.T) {
	setupHermeticCache(t)

	rawData := rawImageData()
	imageID := "test-concurrent-uncompressed"

	imagesDir := infra.GetImagesDir()
	srcPath := filepath.Join(imagesDir, imageID+".ext4")
	require.NoError(t, os.WriteFile(srcPath, rawData, 0644), "create uncompressed image")

	image := &model.ImageItem{
		ID:               imageID,
		Path:             srcPath,
		FSType:           "ext4",
		CompressedFormat: ptr(""),
	}

	s := NewService(fakeRepo{})
	paths := concurrentEnsureCached(t, s, image, 50)

	first := paths[0]
	for i, p := range paths {
		require.Equal(t, first, p, "all goroutines should return the same cached path (goroutine %d)", i)
	}
	assertCachedFile(t, first, rawData)
}

// writeRootfsTar writes a minimal rootfs tarball containing a root-owned
// symlink and a root-owned regular file. Ownership is set to uid/gid 0 so
// the test can verify that createExt4FromTar preserves it.
func writeRootfsTar(t *testing.T, path string) {
	t.Helper()

	f, err := os.Create(path)
	require.NoError(t, err, "create tarball")
	defer f.Close()

	tw := tar.NewWriter(f)
	defer tw.Close()

	now := time.Now()

	hdr := &tar.Header{
		Name:     "bin",
		Typeflag: tar.TypeSymlink,
		Linkname: "usr/bin",
		Mode:     0777,
		Uid:      0,
		Gid:      0,
		ModTime:  now,
	}
	require.NoError(t, tw.WriteHeader(hdr), "write /bin symlink header")

	hdr = &tar.Header{
		Name:     "etc/foo",
		Typeflag: tar.TypeReg,
		Mode:     0644,
		Uid:      0,
		Gid:      0,
		Size:     int64(len("foo content\n")),
		ModTime:  now,
	}
	require.NoError(t, tw.WriteHeader(hdr), "write /etc/foo header")
	_, err = tw.Write([]byte("foo content\n"))
	require.NoError(t, err, "write /etc/foo content")
	require.NoError(t, tw.Close(), "close tar writer")
	require.NoError(t, f.Close(), "close tarball")
}

// debugfsStat returns a map of the "User" and "Group" fields from debugfs stat
// output for the given path inside the ext4 image.
func debugfsStat(t *testing.T, imagePath, inodePath string) map[string]string {
	t.Helper()

	result, err := system.DefaultRunner.Run(
		context.Background(),
		[]string{"debugfs", "-R", fmt.Sprintf("stat %s", inodePath), imagePath},
		system.RunCmdOpts{Check: true, Capture: true},
	)
	require.NoError(t, err, "debugfs stat %s failed: %s", inodePath, result.Stdout+result.Stderr)

	re := regexp.MustCompile(`(User|Group):\s+(\d+)`)
	matches := re.FindAllStringSubmatch(result.Stdout, -1)

	m := make(map[string]string)
	for _, match := range matches {
		m[match[1]] = match[2]
	}
	return m
}

// TestCreateExt4FromTar_PreservesOwnership verifies that the fakeroot-based
// tar-to-ext4 conversion keeps root ownership (uid/gid 0) on files and
// symlinks, rather than silently mapping them to the invoking user.
func TestCreateExt4FromTar_PreservesOwnership(t *testing.T) {
	setupHermeticCache(t)
	ctx := context.Background()

	if _, err := exec.LookPath("debugfs"); err != nil {
		t.Skip("debugfs not found in PATH")
	}

	tmp := t.TempDir()
	tarPath := filepath.Join(tmp, "rootfs.tar")
	outputPath := filepath.Join(tmp, "rootfs.img")

	writeRootfsTar(t, tarPath)

	s := NewService(fakeRepo{})
	require.NoError(t, s.createExt4FromTar(ctx, tarPath, outputPath, "dynamic"))

	info, err := os.Stat(outputPath)
	require.NoError(t, err, "output ext4 image should exist")
	require.Positive(t, info.Size(), "output ext4 image should not be empty")

	binStat := debugfsStat(t, outputPath, "/bin")
	require.Equal(t, "0", binStat["User"], "/bin owner uid should be 0")
	require.Equal(t, "0", binStat["Group"], "/bin owner gid should be 0")

	fooStat := debugfsStat(t, outputPath, "/etc/foo")
	require.Equal(t, "0", fooStat["User"], "/etc/foo owner uid should be 0")
	require.Equal(t, "0", fooStat["Group"], "/etc/foo owner gid should be 0")
}
