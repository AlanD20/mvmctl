package network

import (
	"crypto/sha256"
	"fmt"
	"net"
	"strconv"
	"strings"
)

// DefaultVMGuestMAC derives the canonical default specified by ADR-0017.
func DefaultVMGuestMAC(ownerUID uint32, vmID string) [6]byte {
	preimage := "mvmctl:guest-mac:v1\x00" + strconv.FormatUint(uint64(ownerUID), 10) + "\x00" + vmID
	digest := sha256.Sum256([]byte(preimage))
	return [6]byte{0x02, 0xfc, digest[0], digest[1], digest[2], digest[3]}
}

// VMGenerateMAC applies a configured two-byte prefix to the derived guest MAC.
func VMGenerateMAC(ownerUID uint32, vmID, prefix string) string {
	mac := DefaultVMGuestMAC(ownerUID, vmID)
	if prefix == "" {
		return net.HardwareAddr(mac[:]).String()
	}
	return strings.ToLower(prefix) + ":" + net.HardwareAddr(mac[2:]).String()
}

// VMGenerateTAPName generates a TAP device name from network and VM names.
func VMGenerateTAPName(netName, vmName string) string {
	h := sha256.Sum256([]byte(netName + ":" + vmName))
	return fmt.Sprintf("tap-%x", h[:4])
}
