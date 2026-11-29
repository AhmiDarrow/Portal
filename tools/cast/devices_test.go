package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/grandcat/zeroconf"
	"github.com/miekg/dns"
)

const fixtureID = "12345678-abcd-4321-9876-123456789abc"

func TestCastIDAndLocalAddress(t *testing.T) {
	for _, input := range []string{fixtureID, " UUID:12345678ABCD43219876123456789ABC ", "12345678abcd43219876123456789abc"} {
		if got := canonicalID(input); got != fixtureID {
			t.Errorf("canonicalID(%q) = %q", input, got)
		}
	}
	for _, input := range []string{"", "living room", "12345678-abcd-4321-9876-123456789abx", "12345678abcd-4321-9876-123456789abc-"} {
		if got := canonicalID(input); got != "" {
			t.Errorf("canonicalID(%q) unexpectedly accepted %q", input, got)
		}
	}
	for input, want := range map[string]string{
		"192.168.0.2": "192.168.0.2", "169.254.1.8": "169.254.1.8",
		"[::ffff:10.1.2.3]": "10.1.2.3", "[fe80::1%7]": "fe80::1%7",
		"fd00::1": "fd00::1",
	} {
		if got := lanAddress(input); !got.IsValid() || got.String() != want {
			t.Errorf("lanAddress(%q) = %v, want %s", input, got, want)
		}
	}
	for _, input := range []string{"127.0.0.1", "::1", "0.0.0.0", "224.0.0.1", "8.8.8.8", "fe80::1", "1.1.1.1:8009"} {
		if got := lanAddress(input); got.IsValid() {
			t.Errorf("lanAddress(%q) accepted %v", input, got)
		}
	}
}

func TestMDNSDevice(t *testing.T) {
	entry := &zeroconf.ServiceEntry{
		Port:     8012,
		Text:     []string{"id=12345678ABCD43219876123456789ABC", `fn=Salon \195\137cran`, "md=Cast TV"},
		AddrIPv4: []net.IP{net.ParseIP("8.8.8.8")},
		AddrIPv6: []net.IP{net.ParseIP("fe80::abcd")},
	}
	want := device{ID: fixtureID, Name: "Salon Écran", Host: "fe80::abcd%7", Model: "Cast TV", Port: 8012}
	if got, ok := mdnsDevice(entry, "7"); !ok || got != want {
		t.Fatalf("mdnsDevice = %+v, %v, want %+v", got, ok, want)
	}
	if got, ok := mdnsDevice(entry, ""); ok {
		t.Fatalf("mDNS accepted a public or unscoped address: %+v", got)
	}
	entry.AddrIPv4 = append(entry.AddrIPv4, net.ParseIP("192.168.0.8"))
	if got, ok := mdnsDevice(entry, "7"); !ok || got.Host != "192.168.0.8" {
		t.Fatalf("mDNS did not prefer the valid IPv4 address: %+v, %v", got, ok)
	}
}

func TestLegacyCastRepliesAcrossPackets(t *testing.T) {
	replies := castDNSReplies{
		instances: make(map[string]*castDNSInstance),
		addresses: make(map[string][]net.IP),
	}
	message := func(records ...string) *dns.Msg {
		t.Helper()
		msg := &dns.Msg{}
		for _, raw := range records {
			record, err := dns.NewRR(raw)
			if err != nil {
				t.Fatalf("bad fixture record: %v", err)
			}
			msg.Answer = append(msg.Answer, record)
		}
		return msg
	}
	instance := "Room-TV._googlecast._tcp.local."
	other := "Other-TV._googlecast._tcp.local."
	first := message(
		castDNSService+" 120 IN PTR "+instance,
		"_http._tcp.local. 120 IN PTR "+other,
		instance+` 120 IN TXT "id=12345678abcd43219876123456789abc" "fn=Room TV" "md=Test Model"`,
		"room-host.local. 120 IN A 8.8.8.8",
	)
	if rows := replies.add(first, "7"); len(rows) != 0 {
		t.Fatalf("incomplete DNS-SD reply produced devices: %+v", rows)
	}
	if _, present := replies.instances[strings.ToLower(other)]; present {
		t.Fatal("cached a PTR from an unrelated service")
	}
	second := message(
		strings.ToUpper(instance)+" 120 IN SRV 0 0 8009 ROOM-HOST.local.",
		"ROOM-HOST.local. 120 IN A 192.168.0.8",
	)
	want := []device{{ID: fixtureID, Name: "Room TV", Host: "192.168.0.8", Model: "Test Model", Port: 8009}}
	if got := replies.add(second, "7"); !reflect.DeepEqual(got, want) {
		t.Fatalf("assembled devices = %+v, want %+v", got, want)
	}
}

func TestEurekaDevices(t *testing.T) {
	const body = `{
		"name": "Default TV",
		"device_info": {"ssdp_udn":"uuid:12345678-abcd-4321-9876-123456789abc","name":"Living Room","model_name":"Cast TV"},
		"multizone":{"groups":[
			{"uuid":"76543210-0123-4567-89ab-0123456789ab","name":"All speakers","elected_leader":"self","cast_port":32000},
			{"uuid":"76543210-0123-4567-89ab-0123456789ac","name":"Spoofed leader","elected_leader":"8.8.8.8:32000","cast_port":32000}
		]}
	}`
	want := []device{
		{ID: fixtureID, Name: "Living Room", Host: "192.168.0.8", Model: "Cast TV", Port: 8009},
		{ID: "76543210-0123-4567-89ab-0123456789ab", Name: "All speakers", Host: "192.168.0.8", Model: "Google Cast Group", Port: 32000},
	}
	got := eurekaDevices([]byte(body), "192.168.0.8")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("eurekaDevices = %+v, want %+v", got, want)
	}
}

type eurekaRoundTripper func(*http.Request) (*http.Response, error)

func (r eurekaRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return r(req)
}

func TestEurekaProbeIsPinnedAndBounded(t *testing.T) {
	addr := netip.MustParseAddr("fe80::1%7")
	client := &http.Client{
		Transport: eurekaRoundTripper(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet || req.URL.String() != "https://[fe80::1%257]:8443/setup/eureka_info?params=device_info,name,multizone" {
				t.Fatalf("unexpected eureka request: %v", req.URL)
			}
			if deadline, ok := req.Context().Deadline(); !ok || time.Until(deadline) > 1200*time.Millisecond {
				t.Fatal("eureka request lacks a bounded deadline")
			}
			valid := `{"ssdp_udn":"` + fixtureID + `"}`
			data := valid + strings.Repeat(" ", 64*1024)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(data))}, nil
		}),
	}
	if rows := probeEureka(context.Background(), client, "https", addr, "8443"); len(rows) > 0 {
		t.Fatalf("oversized response produced rows: %+v", rows)
	}
}

func TestConfiguredHostsAndExpiredScan(t *testing.T) {
	t.Setenv("PORTAL_CAST_HOSTS", " 192.168.0.8, room.Local, ROOM.local, ,192.168.0.8 ")
	if got := knownHosts(); !reflect.DeepEqual(got, []string{"192.168.0.8", "room.Local"}) {
		t.Fatalf("knownHosts = %v", got)
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	rows, err := discoverDevices(ctx, knownHosts(), fixtureID)
	if err != nil || rows == nil || len(rows) != 0 {
		t.Fatalf("expired discovery = %+v, %v, want a nonnil empty list", rows, err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	rows, err = discoverDevices(ctx, nil, "")
	if !errors.Is(err, context.Canceled) || rows == nil || len(rows) != 0 {
		t.Fatalf("canceled discovery = %+v, %v", rows, err)
	}
}
