package wifi

import "testing"

func TestParseActiveWifiOutput(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		wantUUID string
		wantDev  string
	}{
		{
			name:     "wireless_after_loopback",
			in:       "1111:loopback:lo\n2222-3333:802-11-wireless:wlo1\n",
			wantUUID: "2222-3333",
			wantDev:  "wlo1",
		},
		{
			name:     "wifi_short_type",
			in:       "abcd:wifi:wlan0\n",
			wantUUID: "abcd",
			wantDev:  "wlan0",
		},
		{
			name:     "none",
			in:       "1111:ethernet:eth0\n",
			wantUUID: "",
			wantDev:  "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			uuid, dev := parseActiveWifiOutput(tc.in)
			if uuid != tc.wantUUID || dev != tc.wantDev {
				t.Fatalf("got (%q, %q), want (%q, %q)", uuid, dev, tc.wantUUID, tc.wantDev)
			}
		})
	}
}

func TestParseFirstWifiDeviceOutput(t *testing.T) {
	if got := parseFirstWifiDeviceOutput("lo:loopback\nwlo1:wifi\n"); got != "wlo1" {
		t.Fatalf("got %q, want wlo1", got)
	}
}

func TestParseNMFieldIPv4(t *testing.T) {
	in := "IP4.ADDRESS[1]:127.0.0.1/8\nIP4.ADDRESS[1]:10.42.0.1/24\n"
	if got := parseNMFieldIPv4(in); got != "10.42.0.1" {
		t.Fatalf("got %q, want 10.42.0.1", got)
	}
}

func TestParseIwFrequencyMHz(t *testing.T) {
	sample := "Interface wlo1\n\ttype AP\n\tchannel 48 (5240 MHz), width: 80 MHz\n"
	if got := parseIwFrequencyMHz(sample); got != 5240 {
		t.Fatalf("got %d, want 5240", got)
	}
	if got := parseIwFrequencyMHz("Interface wlo1\n\ttype managed\n"); got != 2437 {
		t.Fatalf("fallback freq = %d, want 2437", got)
	}
}
