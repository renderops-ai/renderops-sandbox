package rpc

import "testing"

func TestAddress(t *testing.T) {
	for serviceURL, want := range map[string]string{
		"http://10.0.2.146:9876":  "10.0.2.146:9876",
		"http://10.0.0.180:8090/": "10.0.0.180:8090",
		"http://worker-1":         "worker-1:80",
		"https://10.0.2.146":      "",
		"10.0.2.146:9876":         "",
		"":                        "",
	} {
		got, err := Address(serviceURL)
		if (err != nil) != (want == "") || got != want {
			t.Errorf("Address(%q) = %q, %v; want %q", serviceURL, got, err, want)
		}
	}
}
