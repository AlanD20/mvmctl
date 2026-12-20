package disk_test

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/disk"
)

func TestVHDStandaloneDiskTypes(t *testing.T) {
	for name, kind := range map[string]uint32{"fixed": 2, "dynamic": 3, "differencing": 4} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "disk.vhd")
			footer := make([]byte, 512)
			copy(footer, "conectix")
			binary.BigEndian.PutUint32(footer[8:], 2)
			binary.BigEndian.PutUint32(footer[60:], kind)
			require.NoError(t, os.WriteFile(path, footer, 0600))
			err := disk.ValidateVHD(path, 512)
			if kind == 4 {
				require.ErrorContains(t, err, "differencing")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestVHDXStandaloneFileParameters(t *testing.T) {
	// Minimal MS-VHDX tables locate file parameters independently of the payload.
	for name, tc := range map[string]struct {
		flags  uint32
		offset uint32
		want   string
	}{
		"dynamic":          {offset: 65536},
		"fixed":            {flags: 1, offset: 65536},
		"differencing":     {flags: 2, offset: 65536, want: "differencing"},
		"outside metadata": {offset: 1 << 20, want: "invalid VHDX file parameters"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "disk.vhdx")
			data := make([]byte, 2<<20)
			copy(data, "vhdxfile")
			for _, start := range []int{192 << 10, 256 << 10} {
				table := data[start:]
				copy(table, "regi")
				table[8] = 1
				copy(table[16:], []byte{6, 162, 124, 139, 144, 71, 154, 75, 184, 254, 87, 95, 5, 15, 136, 110})
				binary.LittleEndian.PutUint64(table[32:], 1<<20)
				binary.LittleEndian.PutUint32(table[40:], 1<<20)
			}
			meta := data[1<<20:]
			copy(meta, "metadata")
			meta[10] = 1
			copy(meta[32:], []byte{55, 103, 161, 202, 54, 250, 67, 77, 179, 182, 51, 240, 170, 68, 231, 107})
			binary.LittleEndian.PutUint32(meta[48:], tc.offset)
			meta[52] = 8
			binary.LittleEndian.PutUint32(meta[65540:], tc.flags)
			require.NoError(t, os.WriteFile(path, data, 0600))
			err := disk.ValidateVHDX(path, int64(len(data)))
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
