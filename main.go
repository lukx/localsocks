package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/things-go/go-socks5"
)

// InterfaceDialer is a custom dialer that binds to a specific network interface
// and handles temporary outages.
type InterfaceDialer struct {
	ifaceName   string
	mu          sync.Mutex
	lastAttempt time.Time
	backoff     time.Duration
}

// NewInterfaceDialer creates a new InterfaceDialer.
func NewInterfaceDialer(ifaceName string) *InterfaceDialer {
	return &InterfaceDialer{
		ifaceName: ifaceName,
		backoff:   time.Second, // Initial backoff duration
	}
}

// DialContext attempts to dial a connection through the configured network interface.
// If the interface is down, it will log the error and apply an exponential backoff.
func (d *InterfaceDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.backoff > time.Minute {
		log.Fatalf("Interface %s has been down for too long. Exiting.", d.ifaceName)
	}

	// Simple backoff logic
	if time.Since(d.lastAttempt) < d.backoff {
		return nil, fmt.Errorf("interface %s is down, backing off", d.ifaceName)
	}

	dialer, err := d.getNetDialer(network)
	if err != nil {
		log.Printf("ERROR: Interface %s unavailable: %v. Backing off for %s.", d.ifaceName, err, d.backoff)
		d.lastAttempt = time.Now()
		d.backoff *= 2 // Exponential backoff
		if d.backoff > time.Minute {
			d.backoff = time.Minute // Cap backoff at 1 minute
		}
		return nil, err
	}

	// If we succeed, reset the backoff
	d.backoff = time.Second
	d.lastAttempt = time.Time{} // Reset last attempt time

	return dialer.DialContext(ctx, network, address)
}

func (d *InterfaceDialer) getNetDialer(network string) (*net.Dialer, error) {
	iface, err := net.InterfaceByName(d.ifaceName)
	if err != nil {
		return nil, fmt.Errorf("could not find interface %s: %w", d.ifaceName, err)
	}

	addrs, err := iface.Addrs()
	if err != nil {
		return nil, fmt.Errorf("could not get addresses for interface %s: %w", d.ifaceName, err)
	}

	var localAddr net.Addr
	for _, addr := range addrs {
		if ipNet, ok := addr.(*net.IPNet); ok && !ipNet.IP.IsLoopback() {
			if ipNet.IP.To4() != nil {
				if strings.HasPrefix(network, "udp") {
					localAddr = &net.UDPAddr{IP: ipNet.IP}
				} else {
					localAddr = &net.TCPAddr{IP: ipNet.IP}
				}
				break
			}
		}
	}

	if localAddr == nil {
		return nil, fmt.Errorf("no suitable IPv4 address found for interface %s", d.ifaceName)
	}

	return &net.Dialer{LocalAddr: localAddr}, nil
}

func getmacOSDHCPDNSServers(iface string) []string {
	cmd := exec.Command("ipconfig", "getpacket", iface)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil
	}

	re := regexp.MustCompile(`domain_name_server\s*\(ip_mult\)\s*:\s*\{([^}]+)\}`)
	matches := re.FindStringSubmatch(out.String())
	if len(matches) < 2 {
		return nil
	}

	fields := strings.FieldsFunc(matches[1], func(r rune) bool {
		return r == ',' || r == ' '
	})

	var servers []string
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f != "" {
			servers = append(servers, f+":53")
		}
	}
	return servers
}

type CustomResolver struct {
	dialer     *InterfaceDialer
	dnsServers []string
}

func (r *CustomResolver) Resolve(ctx context.Context, name string) (context.Context, net.IP, error) {
	var lastErr error
	for _, dnsServer := range r.dnsServers {
		resolver := &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				return r.dialer.DialContext(ctx, network, dnsServer)
			},
		}
		ips, err := resolver.LookupIPAddr(ctx, name)
		if err == nil && len(ips) > 0 {
			for _, ip := range ips {
				if ip.IP.To4() != nil {
					return ctx, ip.IP, nil
				}
			}
			return ctx, ips[0].IP, nil
		}
		if err != nil {
			lastErr = err
		}
	}
	if lastErr != nil {
		return ctx, nil, lastErr
	}
	return ctx, nil, fmt.Errorf("failed to resolve name %s", name)
}

func main() {
	port := 10800
	var listener net.Listener
	var err error

	for {
		addr := "127.0.0.1:" + strconv.Itoa(port)
		listener, err = net.Listen("tcp", addr)
		if err == nil {
			break
		}
		log.Printf("Port %d is busy, trying next port", port)
		port++
	}
	defer listener.Close()

	log.Printf("SOCKS proxy listening on %s", listener.Addr().String())

	var dialer func(ctx context.Context, network, address string) (net.Conn, error)
	var resolver socks5.NameResolver
	ifaceName := os.Getenv("LOCALSOCKS_INTERFACE")
	if ifaceName == "" {
		log.Println("WARNING: LOCALSOCKS_INTERFACE not set. Using default system interface.")
		dialer = (&net.Dialer{}).DialContext
	} else {
		log.Printf("Binding upstream connections to interface %s", ifaceName)
		customDialer := NewInterfaceDialer(ifaceName)
		dialer = customDialer.DialContext

		// Determine DNS servers to use
		var dnsServers []string
		if dnsEnv := os.Getenv("LOCALSOCKS_DNS"); dnsEnv != "" {
			for _, s := range strings.Split(dnsEnv, ",") {
				s = strings.TrimSpace(s)
				if s != "" {
					if !strings.Contains(s, ":") {
						s += ":53"
					}
					dnsServers = append(dnsServers, s)
				}
			}
		} else {
			dnsServers = getmacOSDHCPDNSServers(ifaceName)
		}

		// Add common reliable public DNS servers as fallbacks
		dnsServers = append(dnsServers, "1.1.1.1:53", "8.8.8.8:53")
		log.Printf("Using DNS servers for name resolution: %v", dnsServers)

		resolver = &CustomResolver{
			dialer:     customDialer,
			dnsServers: dnsServers,
		}
	}

	var options []socks5.Option
	options = append(options, socks5.WithDial(dialer))
	if resolver != nil {
		options = append(options, socks5.WithResolver(resolver))
	}

	server := socks5.NewServer(options...)

	if err := server.Serve(listener); err != nil {
		log.Fatalf("failed to start server: %v", err)
	}
}
