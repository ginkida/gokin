package security

import (
	"net"
	"testing"
)

// The validator shipped for a long time with a rule that blocked every IPv4
// address, and no test noticed because every test asserted a refusal. A
// filter needs the positive half pinned as firmly as the negative one.
func TestIPValidatorAllowsPublicAddresses(t *testing.T) {
	v := NewIPValidator()
	for _, address := range []string{
		"140.82.121.4",        // github.com
		"185.199.108.133",     // githubusercontent.com
		"8.8.8.8",             // public resolver
		"1.1.1.1",             //
		"172.15.255.255",      // just below 172.16/12
		"172.32.0.1",          // just above it
		"100.63.255.255",      // just below CGNAT
		"11.0.0.1",            // just above 10/8
		"198.18.0.1",          // fake-IP DNS proxies (Clash, sing-box) answer from here
		"::ffff:140.82.121.4", // IPv4-mapped public address
		"64:ff9b::8c52:7904",  // NAT64 form of 140.82.121.4
		"2606:50c0:8000::154", // public IPv6
		"2001:4860:4860::8888",
	} {
		ip := net.ParseIP(address)
		if ip == nil {
			t.Fatalf("bad fixture %q", address)
		}
		if v.isBlockedIP(ip) {
			t.Errorf("public address %s is blocked", address)
		}
		if result := v.ValidateURL("https://" + net.JoinHostPort(address, "443") + "/x"); !result.Valid {
			t.Errorf("URL with public address %s rejected: %s", address, result.Reason)
		}
	}
}

func TestIPValidatorBlocksInternalAddressesInEveryForm(t *testing.T) {
	v := NewIPValidator()
	for _, address := range []string{
		"0.0.0.0", "0.1.2.3", "127.0.0.1", "127.255.255.254", "10.0.0.1", "172.16.0.1", "172.31.255.255",
		"192.168.1.1", "169.254.169.254", "100.64.0.1", "224.0.0.1", "255.255.255.255",
		"::", "::1", "::127.0.0.1", "fe80::1", "fc00::1", "fd12:3456::1", "ff02::1",
		"::ffff:127.0.0.1", "::ffff:10.0.0.1", "::ffff:169.254.169.254", "::ffff:0.0.0.0",
		"64:ff9b::7f00:1",    // NAT64 form of 127.0.0.1
		"64:ff9b::a9fe:a9fe", // NAT64 form of 169.254.169.254
		"64:ff9b::a00:1",     // NAT64 form of 10.0.0.1
		"2002:7f00:1::1", "2001:db8::1", "fec0::1", "64:ff9b:1::a00:1", "::ffff:0:a00:1", "168.63.129.16",
		"::ffff:168.63.129.16",
	} {
		ip := net.ParseIP(address)
		if ip == nil {
			t.Fatalf("bad fixture %q", address)
		}
		if !v.isBlockedIP(ip) {
			t.Errorf("internal address %s is allowed", address)
		}
		if result := v.ValidateURL("http://" + net.JoinHostPort(address, "80") + "/x"); result.Valid {
			t.Errorf("URL with internal address %s accepted", address)
		}
	}
	if !v.isBlockedIP(net.IP{1, 2, 3}) {
		t.Error("malformed IP is allowed")
	}
}

// No blocked network may cover the public IPv4 space, whatever form it is
// written in.
func TestIPValidatorBlockedNetworksDoNotSwallowIPv4(t *testing.T) {
	v := NewIPValidator()
	probe := net.ParseIP("93.184.216.34")
	for _, network := range v.blockedNetworks {
		if network.Contains(probe) {
			t.Errorf("blocked network %s contains public address %s", network, probe)
		}
	}
}

func TestIPValidatorExplicitIPv6RuleCoversNAT64Form(t *testing.T) {
	v := NewIPValidator()
	if err := v.AddBlockedNetwork("64:ff9b::/96"); err != nil {
		t.Fatal(err)
	}
	if !v.isBlockedIP(net.ParseIP("64:ff9b::8c52:7904")) {
		t.Fatal("explicit NAT64 rule ignored for a public embedded address")
	}
}
