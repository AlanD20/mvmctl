package jailer

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/model"
)

func TestVMDeviceAdmissionCountsNICByPlacement(t *testing.T) {
	// Each configuration includes rootfs, a cloud-init ISO and vsock. MMIO also
	// uses two ACPI interrupts, plus RTC and serial on ARM with console enabled.
	// Firecracker v1.17.0 has 19 x86 MMIO GSIs, 96 ARM MMIO GSIs, and 31 usable PCI slots.
	profiles := []struct {
		name           string
		architecture   string
		budgetError    string
		managedMax     int
		networklessMax int
		pci            bool
	}{
		{"x86 MMIO", "x86_64", "complete MMIO interrupt budget", 13, 14, false},
		{"ARM MMIO with serial", "aarch64", "complete MMIO interrupt budget", 88, 89, false},
		{"x86 PCI", "x86_64", "PCI slot or MSI-X budget", 27, 28, true},
	}
	for _, profile := range profiles {
		t.Run(profile.name, func(t *testing.T) {
			placements := []struct {
				placement model.VMNetworkPlacement
				max       int
			}{
				{model.VMNetworkPlacementManaged, profile.managedMax},
				{model.VMNetworkPlacementNetworkless, profile.networklessMax},
			}
			for _, tc := range placements {
				t.Run(string(tc.placement), func(t *testing.T) {
					intent := testVMFirecrackerLaunchIntent(cloudInitPresent)
					intent.cpuConfig = nil
					intent.networkPlacement = tc.placement
					if tc.placement == model.VMNetworkPlacementNetworkless {
						intent.guestMAC = ""
						intent.tapIdentity = vmFirecrackerTapIdentity{}
					}
					intent.pciEnabled = profile.pci
					release := testReleaseIdentity()
					release.version = infra.QualifiedVMLaunchFirecrackerVersion
					release.architecture = profile.architecture
					intent.deviceProfile = &vmFirecrackerDeviceProfile{release: release}
					volumes := make([]vmVolumeResourceSpec, tc.max+1)
					for index := range volumes {
						volumes[index] = vmVolumeResourceSpec{
							id: vmVolumeResourceID(fmt.Sprintf("%064x", index+1)), expectedBytes: 8 << 20,
							access: vmVolumeReadWrite, cacheType: model.CacheTypeWriteback,
						}
					}

					intent.volumes = volumes[:tc.max]
					_, err := marshalVMFirecrackerLaunchIntent(intent)
					require.NoError(t, err)
					intent.volumes = volumes
					_, err = marshalVMFirecrackerLaunchIntent(intent)
					assert.ErrorContains(t, err, profile.budgetError)

					if profile.pci {
						authority := vmLaunchDeviceAuthority{
							Release:          ReleaseSlot{Version: release.version, Architecture: release.architecture},
							NetworkPlacement: tc.placement, PCIEnabled: true, CloudInit: true, Vsock: true,
						}
						assert.NoError(t, authority.admitVolumeCount(tc.max))
						assert.ErrorContains(t, authority.admitVolumeCount(tc.max+1), profile.budgetError)
					}
				})
			}
		})
	}
}
