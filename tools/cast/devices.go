package main

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/grandcat/zeroconf"
	"github.com/miekg/dns"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

const castPort = 8009

type device struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Host  string `json:"host"`
	Model string `json:"model"`
	Port  int    `json:"port"`
}

func canonicalID(raw string) string {
	id := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(raw)), "uuid:")
	if len(id) == 36 {
		if id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' {
			return ""
		}
		id = strings.ReplaceAll(id, "-", "")
	}
	if len(id) != 32 {
		return ""
	}
	if _, err := hex.DecodeString(id); err != nil {
		return ""
	}
	return id[:8] + "-" + id[8:12] + "-" + id[12:16] + "-" + id[16:20] + "-" + id[20:]
}

func knownHosts() []string {
	return uniqueHosts(strings.Split(os.Getenv("PORTAL_CAST_HOSTS"), ","))
}

func uniqueHosts(hosts []string) []string {
	result := make([]string, 0, len(hosts))
	seen := make(map[string]bool)
	for _, host := range hosts {
		host = strings.TrimSpace(host)
		key := strings.ToLower(host)
		if host != "" && !seen[key] {
			result = append(result, host)
			seen[key] = true
		}
	}
	return result
}

// lanAddress excludes loopback, multicast and public addresses even if an
// untrusted mDNS response or a DNS lookup names one.
func lanAddress(raw string) netip.Addr {
	host := strings.TrimSpace(raw)
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	addr = addr.Unmap()
	if !addr.IsPrivate() && !addr.IsLinkLocalUnicast() {
		return netip.Addr{}
	}
	if addr.Is6() && addr.IsLinkLocalUnicast() {
		zone := addr.Zone()
		if index, err := strconv.Atoi(zone); err == nil && index > 0 {
			return addr.WithZone(strconv.Itoa(index))
		}
		if zone != "" {
			if iface, err := net.InterfaceByName(zone); err == nil {
				return addr.WithZone(strconv.Itoa(iface.Index))
			}
		}
		return netip.Addr{}
	}
	return addr.WithZone("")
}

func dnsName(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func resolveLAN(ctx context.Context, host string) []netip.Addr {
	if addr := lanAddress(host); addr.IsValid() {
		return []netip.Addr{addr}
	}
	if _, err := netip.ParseAddr(host); err == nil || !dnsName(host) {
		return nil
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil
	}
	var local []netip.Addr
	for _, addr := range addrs {
		if candidate := lanAddress(addr.String()); candidate.IsValid() {
			local = append(local, candidate)
		}
	}
	return local
}

func castLabel(value string) string {
	// miekg/dns escapes UTF-8 octets in presentation-format TXT records.
	var text strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' && i+1 < len(value) {
			if i+3 < len(value) {
				digits := value[i+1 : i+4]
				if n, err := strconv.ParseUint(digits, 10, 8); err == nil {
					text.WriteByte(byte(n))
					i += 3
					continue
				}
			}
			if value[i+1] == '\\' || value[i+1] == '"' {
				i++
			}
		}
		text.WriteByte(value[i])
	}
	return strings.TrimSpace(strings.ToValidUTF8(text.String(), "\uFFFD"))
}

func withDeviceName(row device) device {
	if row.Name == "" {
		row.Name = "Cast device"
	}
	return row
}

func mdnsDevice(entry *zeroconf.ServiceEntry, zone string) (device, bool) {
	if entry == nil || entry.Port <= 0 || entry.Port > 65535 {
		return device{}, false
	}
	row := device{Port: entry.Port}
	for _, field := range entry.Text {
		key, value, _ := strings.Cut(field, "=")
		switch key {
		case "id":
			row.ID = canonicalID(value)
		case "fn":
			row.Name = castLabel(value)
		case "md":
			row.Model = castLabel(value)
		}
	}
	if row.ID == "" {
		return device{}, false
	}
	for _, addresses := range [][]net.IP{entry.AddrIPv4, entry.AddrIPv6} {
		for _, ip := range addresses {
			addr, ok := netip.AddrFromSlice(ip)
			if !ok {
				continue
			}
			if addr.Is6() && !addr.Is4In6() && addr.IsLinkLocalUnicast() && zone != "" {
				addr = addr.WithZone(zone)
			}
			if addr := lanAddress(addr.String()); addr.IsValid() {
				row.Host = addr.String()
				return withDeviceName(row), true
			}
		}
	}
	return device{}, false
}

type eurekaInfo struct {
	ID    string `json:"ssdp_udn"`
	Name  string `json:"name"`
	Model string `json:"model_name"`
}

type eurekaGroup struct {
	ID     string `json:"uuid"`
	Name   string `json:"name"`
	Leader string `json:"elected_leader"`
	Port   int    `json:"cast_port"`
}

type eurekaResponse struct {
	eurekaInfo
	DeviceInfo eurekaInfo `json:"device_info"`
	Multizone  struct {
		Groups        []eurekaGroup `json:"groups"`
		DynamicGroups []eurekaGroup `json:"dynamic_groups"`
	} `json:"multizone"`
}

func eurekaDevices(body []byte, host string) []device {
	var info eurekaResponse
	if json.Unmarshal(body, &info) != nil {
		return nil
	}
	var rows []device
	local := info.DeviceInfo
	if local.ID == "" {
		local.ID = info.ID
	}
	if local.Name == "" {
		local.Name = info.Name
	}
	if local.Model == "" {
		local.Model = info.Model
	}
	if id := canonicalID(local.ID); id != "" {
		rows = append(rows, withDeviceName(device{
			ID: id, Name: strings.TrimSpace(local.Name), Host: host,
			Model: strings.TrimSpace(local.Model), Port: castPort,
		}))
	}
	for _, groups := range [][]eurekaGroup{info.Multizone.Groups, info.Multizone.DynamicGroups} {
		for _, group := range groups {
			id := canonicalID(group.ID)
			// This host can identify the groups it leads. Discover other
			// leaders by mDNS or their own explicitly configured addresses.
			if id != "" && group.Leader == "self" && group.Port > 0 && group.Port <= 65535 {
				rows = append(rows, withDeviceName(device{
					ID: id, Name: strings.TrimSpace(group.Name), Host: host,
					Model: "Google Cast Group", Port: group.Port,
				}))
			}
		}
	}
	return rows
}

func probeEureka(ctx context.Context, client *http.Client, scheme string, addr netip.Addr, port string) []device {
	const maxReply = 64 * 1024
	ctx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	target := url.URL{
		Scheme: scheme, Host: net.JoinHostPort(addr.String(), port),
		Path: "/setup/eureka_info", RawQuery: "params=device_info,name,multizone",
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	if err != nil || len(body) > maxReply {
		return nil
	}
	return eurekaDevices(body, addr.String())
}

func probeKnownHosts(ctx context.Context, hosts []string, output chan<- device) {
	defer close(output)
	transport := &http.Transport{
		DisableKeepAlives: true,
		// Devices use self-signed certificates. Only resolved, pinned LAN IPs
		// on the setup ports are used here, with redirects and proxies off.
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	var workers sync.WaitGroup
	workersCount := min(4, len(hosts))
	for worker := 0; worker < workersCount; worker++ {
		workers.Add(1)
		go func(worker int) {
			defer workers.Done()
			for i := worker; i < len(hosts) && ctx.Err() == nil; i += workersCount {
				hostCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				for _, addr := range resolveLAN(hostCtx, hosts[i]) {
					rows := probeEureka(hostCtx, client, "https", addr, "8443")
					if len(rows) == 0 && hostCtx.Err() == nil {
						rows = probeEureka(hostCtx, client, "http", addr, "8008")
					}
					for _, row := range rows {
						select {
						case output <- row:
						case <-ctx.Done():
						}
					}
					if len(rows) > 0 || hostCtx.Err() != nil {
						break
					}
				}
				cancel()
			}
		}(worker)
	}
	workers.Wait()
}

func browseCast(ctx context.Context, output chan<- device, options []zeroconf.ClientOption, zone string) error {
	resolver, err := zeroconf.NewResolver(options...)
	if err != nil {
		return err
	}
	entries := make(chan *zeroconf.ServiceEntry, 16)
	err = resolver.Browse(ctx, "_googlecast._tcp", "local", entries)
	go func() {
		// Drain until the resolver closes entries. It may be mid-send when
		// cancellation arrives and otherwise cannot clean up its sockets.
		for entry := range entries {
			if row, valid := mdnsDevice(entry, zone); valid {
				select {
				case output <- row:
				case <-ctx.Done():
				}
			}
		}
	}()
	return err
}

const castDNSService = "_googlecast._tcp.local."

type castDNSInstance struct {
	announced bool
	target    string
	port      int
	text      []string
}

type castDNSReplies struct {
	instances map[string]*castDNSInstance
	addresses map[string][]net.IP
}

func (r *castDNSReplies) instance(name string) *castDNSInstance {
	if instance := r.instances[name]; instance != nil {
		return instance
	}
	if len(r.instances) >= 256 || !strings.HasSuffix(name, "."+castDNSService) {
		return nil
	}
	instance := &castDNSInstance{}
	r.instances[name] = instance
	return instance
}

func (r *castDNSReplies) add(msg *dns.Msg, zone string) []device {
	for _, section := range [][]dns.RR{msg.Answer, msg.Ns, msg.Extra} {
		for _, rr := range section {
			header := rr.Header()
			if header.Ttl == 0 || header.Class&0x7fff != dns.ClassINET {
				continue
			}
			name := strings.ToLower(header.Name)
			switch record := rr.(type) {
			case *dns.PTR:
				if name == castDNSService {
					if instance := r.instance(strings.ToLower(record.Ptr)); instance != nil {
						instance.announced = true
					}
				}
			case *dns.SRV:
				if instance := r.instance(name); instance != nil {
					instance.target = strings.ToLower(record.Target)
					instance.port = int(record.Port)
				}
			case *dns.TXT:
				if instance := r.instance(name); instance != nil {
					instance.text = record.Txt
				}
			case *dns.A:
				r.addAddress(name, record.A)
			case *dns.AAAA:
				r.addAddress(name, record.AAAA)
			}
		}
	}
	var rows []device
	for _, instance := range r.instances {
		if !instance.announced {
			continue
		}
		entry := &zeroconf.ServiceEntry{Port: instance.port, Text: instance.text}
		for _, address := range r.addresses[instance.target] {
			if addr4 := address.To4(); addr4 != nil {
				entry.AddrIPv4 = append(entry.AddrIPv4, addr4)
			} else {
				entry.AddrIPv6 = append(entry.AddrIPv6, address)
			}
		}
		if row, valid := mdnsDevice(entry, zone); valid {
			rows = append(rows, row)
		}
	}
	return rows
}

func (r *castDNSReplies) addAddress(name string, ip net.IP) {
	addresses := r.addresses[name]
	for _, existing := range addresses {
		if existing.Equal(ip) {
			return
		}
	}
	if len(addresses) < 8 && (len(addresses) > 0 || len(r.addresses) < 256) {
		r.addresses[name] = append(addresses, ip)
	}
}

func legacyCastSocket(iface *net.Interface, address netip.Addr) (*net.UDPConn, *net.UDPAddr, error) {
	network := "udp4"
	local := &net.UDPAddr{IP: net.IP(address.AsSlice())}
	group := &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}
	if address.Is6() {
		network = "udp6"
		local.Zone = iface.Name
		group.IP, group.Zone = net.ParseIP("ff02::fb"), iface.Name
	}
	conn, err := net.ListenUDP(network, local)
	if err != nil {
		return nil, nil, err
	}
	if address.Is4() {
		packet := ipv4.NewPacketConn(conn)
		if err = packet.SetMulticastInterface(iface); err == nil {
			err = packet.SetMulticastTTL(255)
		}
	} else {
		packet := ipv6.NewPacketConn(conn)
		if err = packet.SetMulticastInterface(iface); err == nil {
			err = packet.SetMulticastHopLimit(255)
		}
	}
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return conn, group, nil
}

func queryLegacyCast(ctx context.Context, output chan<- device, conn *net.UDPConn, group *net.UDPAddr, zone string) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	query := new(dns.Msg).SetQuestion(castDNSService, dns.TypePTR)
	query.RecursionDesired = false
	packet, err := query.Pack()
	if err != nil {
		return
	}
	records := castDNSReplies{
		instances: make(map[string]*castDNSInstance),
		addresses: make(map[string][]net.IP),
	}
	seen := make(map[string]bool)
	buffer := make([]byte, 64*1024)
	for interval := time.Second; ctx.Err() == nil; interval = min(interval*2, 4*time.Second) {
		if conn.SetDeadline(time.Now().Add(interval)) != nil {
			return
		}
		if _, err := conn.WriteToUDP(packet, group); err != nil {
			return
		}
		for {
			n, source, err := conn.ReadFromUDP(buffer)
			if err != nil {
				if failure, ok := err.(net.Error); ok && failure.Timeout() {
					break
				}
				return
			}
			if source.Port != 5353 || !lanAddress(source.AddrPort().Addr().String()).IsValid() {
				continue
			}
			var reply dns.Msg
			if reply.Unpack(buffer[:n]) != nil || !reply.Response || reply.Id != query.Id || reply.Rcode != dns.RcodeSuccess {
				continue
			}
			for _, row := range records.add(&reply, zone) {
				if seen[row.ID] {
					continue
				}
				seen[row.ID] = true
				select {
				case output <- row:
				case <-ctx.Done():
					return
				}
			}
		}
	}
}

// Windows can already have an mDNS listener on port 5353. Bind each query
// socket to its interface address and an ephemeral port instead. RFC 6762
// section 6.7 requires responders to unicast replies to that source port.
func browseLegacyCast(ctx context.Context, output chan<- device, ifaces []net.Interface) bool {
	started := false
	for _, iface := range ifaces {
		if iface.Flags&(net.FlagUp|net.FlagMulticast|net.FlagLoopback) != net.FlagUp|net.FlagMulticast {
			continue
		}
		addresses, _ := iface.Addrs()
		var source4, source6 netip.Addr
		for _, address := range addresses {
			prefix, err := netip.ParsePrefix(address.String())
			if err != nil {
				continue
			}
			addr := prefix.Addr().Unmap()
			if addr.Is4() && !source4.IsValid() {
				source4 = addr
			}
			if addr.Is6() && addr.IsLinkLocalUnicast() {
				source6 = addr
			}
		}
		for _, addr := range []netip.Addr{source4, source6} {
			if !addr.IsValid() {
				continue
			}
			conn, group, err := legacyCastSocket(&iface, addr)
			if err == nil {
				go queryLegacyCast(ctx, output, conn, group, strconv.Itoa(iface.Index))
				started = true
			}
		}
	}
	return started
}

func discoverDevices(ctx context.Context, hosts []string, wanted string) ([]device, error) {
	found := make([]device, 0)
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return found, nil
		}
		return found, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mdns := make(chan device, 16)
	ifaces, _ := net.Interfaces()
	var browseErr error
	if runtime.GOOS != "windows" || !browseLegacyCast(ctx, mdns, ifaces) {
		browseErr = browseCast(ctx, mdns, []zeroconf.ClientOption{zeroconf.SelectIPTraffic(zeroconf.IPv4)}, "")
		for _, iface := range ifaces {
			if iface.Flags&(net.FlagUp|net.FlagMulticast|net.FlagLoopback) != net.FlagUp|net.FlagMulticast {
				continue
			}
			options := []zeroconf.ClientOption{
				zeroconf.SelectIPTraffic(zeroconf.IPv6),
				zeroconf.SelectIfaces([]net.Interface{iface}),
			}
			if err := browseCast(ctx, mdns, options, strconv.Itoa(iface.Index)); err == nil {
				browseErr = nil
			}
		}
	}
	hosts = uniqueHosts(hosts)
	manual := make(chan device, 16)
	go probeKnownHosts(ctx, hosts, manual)
	if browseErr != nil && len(hosts) == 0 {
		return found, browseErr
	}
	seen := make(map[string]bool)
	wantID := canonicalID(wanted)
	add := func(row device) bool {
		if !seen[row.ID] {
			seen[row.ID] = true
			found = append(found, row)
		}
		return wantID != "" && row.ID == wantID
	}
	for {
		select {
		case row := <-mdns:
			if add(row) {
				return found, nil
			}
		case row, ok := <-manual:
			if !ok {
				manual = nil
				continue
			}
			if add(row) {
				return found, nil
			}
		case <-ctx.Done():
			sort.Slice(found, func(i, j int) bool {
				left, right := strings.ToLower(found[i].Name), strings.ToLower(found[j].Name)
				if left == right {
					return found[i].ID < found[j].ID
				}
				return left < right
			})
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return found, nil
			}
			return found, ctx.Err()
		}
	}
}
