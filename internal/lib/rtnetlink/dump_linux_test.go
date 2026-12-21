package rtnetlink

import (
	"encoding/binary"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/mdlayher/netlink"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestRouteDumpAdmissionRequiresUninterruptedTerminal(t *testing.T) {
	t.Parallel()

	const sequence, port = 17, 91
	route := netlink.Message{
		Header: netlink.Header{
			Length:   20,
			Type:     unix.RTM_NEWROUTE,
			Flags:    netlink.Multi,
			Sequence: sequence,
			PID:      port,
		},
		Data: []byte{unix.AF_INET, 0, 0, 0},
	}
	tests := map[string]struct {
		dataFlags netlink.HeaderFlags
		doneFlags netlink.HeaderFlags
		status    int32
		wantError string
	}{
		"complete":            {dataFlags: netlink.Multi, doneFlags: netlink.Multi | netlink.DumpFiltered},
		"interrupted on data": {dataFlags: netlink.Multi | netlink.DumpInterrupted, wantError: "was interrupted"},
		"interrupted on done only": {
			dataFlags: netlink.Multi,
			doneFlags: netlink.Multi | netlink.DumpInterrupted,
			wantError: "was interrupted",
		},
		"partial dump with ENOENT": {
			dataFlags: netlink.Multi,
			doneFlags: netlink.Multi,
			status:    -int32(unix.ENOENT),
			wantError: "failed with terminal status",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			dump := routeDump{
				request:      netlink.Header{Type: unix.RTM_GETROUTE, Sequence: sequence, PID: port},
				responseType: unix.RTM_NEWROUTE,
			}
			dataMessage := route
			dataMessage.Header.Flags = tc.dataFlags
			data, err := dataMessage.MarshalBinary()
			require.NoError(t, err)
			done, err := dump.consume(data)
			assert.False(t, done, "data alone cannot prove completion")
			if tc.dataFlags&netlink.DumpInterrupted != 0 {
				assert.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)

			terminal := netlink.Message{
				Header: netlink.Header{
					Length:   20,
					Type:     netlink.Done,
					Flags:    tc.doneFlags,
					Sequence: sequence,
					PID:      port,
				},
				Data: binary.NativeEndian.AppendUint32(nil, uint32(tc.status)),
			}
			data, err = terminal.MarshalBinary()
			require.NoError(t, err)
			done, err = dump.consume(data)
			if tc.wantError != "" {
				assert.ErrorContains(t, err, tc.wantError)
				assert.NotErrorIs(t, err, unix.ENOENT)
				return
			}
			require.NoError(t, err)
			assert.True(t, done)
			if diff := cmp.Diff([]netlink.Message{route}, dump.replies); diff != "" {
				t.Errorf("admitted messages differ (-want +got):\n%s", diff)
			}
		})
	}
}
