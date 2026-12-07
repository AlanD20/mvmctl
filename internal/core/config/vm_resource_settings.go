package config

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

var vmResourceIntegerKeys = [...]string{
	"mem_size_mib", "vcpu_count", "vsock_port", "cgroup_vmm_headroom_mib",
	"cgroup_cpu_weight", "cgroup_pids_max", "cgroup_swap_max_bytes",
}

func isVMResourceInteger(category, key string) bool {
	return category == "defaults.vm" && slices.Contains(vmResourceIntegerKeys[:], key)
}

func vmResourceInt(value any) (int, error) {
	switch number := value.(type) {
	case int:
		return number, nil
	case int64:
		if int64(int(number)) == number {
			return int(number), nil
		}
	case string:
		if parsed, err := strconv.Atoi(strings.TrimSpace(number)); err == nil {
			return parsed, nil
		}
	case float64:
		limit := math.Ldexp(1, strconv.IntSize-1)
		if number >= -limit && number < limit && math.Trunc(number) == number {
			return int(number), nil
		}
	}
	return 0, fmt.Errorf("expected numeric value representable as a whole integer, got %v", value)
}
