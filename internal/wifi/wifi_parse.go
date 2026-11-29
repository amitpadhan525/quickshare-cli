package wifi

import (
	"net"
	"strconv"
	"strings"
)

func parseActiveWifiOutput(out string) (uuid string, dev string) {
	for _, line := range strings.Split(out, "\n") {
		parts := strings.Split(strings.TrimSpace(line), ":")
		if len(parts) >= 3 && (parts[1] == "802-11-wireless" || parts[1] == "wifi") {
			return parts[0], parts[2]
		}
	}
	return "", ""
}

func parseFirstWifiDeviceOutput(out string) string {
	for _, line := range strings.Split(out, "\n") {
		parts := strings.Split(strings.TrimSpace(line), ":")
		if len(parts) >= 2 && parts[1] == "wifi" && parts[0] != "" {
			return parts[0]
		}
	}
	return ""
}

func parseNMFieldIPv4(out string) string {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		val := strings.TrimPrefix(line, "IP4.ADDRESS[1]:")
		val = strings.TrimPrefix(val, "IP4.ADDRESS:")
		if idx := strings.Index(val, "/"); idx > 0 {
			val = val[:idx]
		}
		val = strings.TrimSpace(val)
		if ip := net.ParseIP(val); ip != nil && ip.To4() != nil && !ip.IsLoopback() {
			return ip.String()
		}
	}
	return ""
}

func parseIwFrequencyMHz(out string) int32 {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "channel ") {
			continue
		}
		if l := strings.IndexByte(line, '('); l >= 0 {
			if r := strings.Index(line[l:], " MHz"); r > 1 {
				if mhz, err := strconv.Atoi(strings.TrimSpace(line[l+1 : l+r])); err == nil && mhz > 0 {
					return int32(mhz)
				}
			}
		}
	}
	return 2437
}
