package vmacceptance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/net/proxy"
)

// Dialer is how this host reaches the Gateway's published addresses.
//
// A cluster on a private network is reached from a workstation through a SOCKS5
// proxy, and every TCP connection the suite dials goes the same way. Proxy is
// empty when the address is directly routable, which is also the case on a
// cluster node.
type Dialer struct {
	// Proxy is a SOCKS5 URL, e.g. socks5h://127.0.0.1:1080. Empty means direct.
	Proxy string
}

const (
	httpTimeout = 30 * time.Second
	sshTimeout  = 30 * time.Second
	dialTimeout = 30 * time.Second
)

// DialContext opens a TCP connection to addr, through the proxy when one is set.
func (d Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, dialTimeout)
		defer cancel()
	}
	if d.Proxy == "" {
		var nd net.Dialer
		return nd.DialContext(ctx, network, addr)
	}
	socks, err := d.socksDialer()
	if err != nil {
		return nil, err
	}
	return socks.DialContext(ctx, network, addr)
}

func (d Dialer) socksDialer() (proxy.ContextDialer, error) {
	u, err := url.Parse(d.Proxy)
	if err != nil {
		return nil, fmt.Errorf("parsing proxy %q: %w", d.Proxy, err)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("proxy %q names no host", d.Proxy)
	}
	var auth *proxy.Auth
	if u.User != nil {
		pw, _ := u.User.Password()
		auth = &proxy.Auth{User: u.User.Username(), Password: pw}
	}
	pd, err := proxy.SOCKS5("tcp", u.Host, auth, proxy.Direct)
	if err != nil {
		return nil, fmt.Errorf("building socks5 dialer for %q: %w", d.Proxy, err)
	}
	cd, ok := pd.(proxy.ContextDialer)
	if !ok {
		return nil, fmt.Errorf("socks5 dialer for %q does not support contexts", d.Proxy)
	}
	return cd, nil
}

// HTTPClient is a client whose every connection goes through the dialer.
func (d Dialer) HTTPClient() *http.Client {
	return &http.Client{
		Timeout: httpTimeout,
		Transport: &http.Transport{
			DialContext:         d.DialContext,
			DisableKeepAlives:   true,
			MaxIdleConnsPerHost: -1,
		},
	}
}

// DialUDP opens a direct UDP connection. A SOCKS5 proxy is not used: the
// library's DialContext carries TCP only, and its UDP associate path is not
// wired up here. A run whose Gateway address is reachable only through a proxy
// must skip the UDP reachability spec; the runbook says so.
func (d Dialer) DialUDP(ctx context.Context, addr string) (net.Conn, error) {
	if d.Proxy != "" {
		return nil, fmt.Errorf("UDP reachability needs a direct route to %s; "+
			"VM_E2E_PROXY=%s only forwards TCP", addr, d.Proxy)
	}
	var nd net.Dialer
	return nd.DialContext(ctx, "udp", addr)
}

// SSHResult is one command's outcome on the far side.
type SSHResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// SSHTarget is the login an ssh endpoint's address names.
type SSHTarget struct {
	User string
	Host string
	Port string
}

// ParseSSHAddress splits the ssh://<user>@<host>:<port> an endpoint publishes.
func ParseSSHAddress(address string) (SSHTarget, error) {
	u, err := url.Parse(address)
	if err != nil {
		return SSHTarget{}, fmt.Errorf("parsing ssh address %q: %w", address, err)
	}
	if u.Scheme != "ssh" {
		return SSHTarget{}, fmt.Errorf("address %q is not an ssh address", address)
	}
	if u.User == nil || u.User.Username() == "" {
		return SSHTarget{}, fmt.Errorf("ssh address %q names no account", address)
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		return SSHTarget{}, fmt.Errorf("ssh address %q: %w", address, err)
	}
	return SSHTarget{User: u.User.Username(), Host: host, Port: port}, nil
}

// Addr is the host:port to dial.
func (t SSHTarget) Addr() string { return net.JoinHostPort(t.Host, t.Port) }

// ParseClientKey turns a private key into the signer a session authenticates
// with.
func ParseClientKey(pem []byte) (ssh.Signer, error) {
	signer, err := ssh.ParsePrivateKey(pem)
	if err != nil {
		return nil, fmt.Errorf("parsing the client key: %w", err)
	}
	return signer, nil
}

var errHostKeyCaptured = errors.New("host key captured")

// SSHPresentedHostKey returns the host key the server presents, without pinning
// it. The guest mints its host key on first boot and persists it under
// /var/lib/cubestack; item 4 compares this value across stop/start.
func (d Dialer) SSHPresentedHostKey(ctx context.Context, addr string) (ssh.PublicKey, error) {
	var presented ssh.PublicKey
	cfg := &ssh.ClientConfig{
		User: "host-key-probe",
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			presented = key
			return errHostKeyCaptured
		},
	}
	hsCtx, cancel := context.WithTimeout(ctx, sshTimeout)
	defer cancel()
	conn, err := d.DialContext(hsCtx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dialing %s: %w", addr, err)
	}
	defer func() { _ = conn.Close() }()
	deadline, _ := hsCtx.Deadline()
	_ = conn.SetDeadline(deadline)
	_, _, _, err = ssh.NewClientConn(conn, addr, cfg)
	if presented == nil {
		return nil, fmt.Errorf("the ssh handshake with %s presented no host key: %w", addr, err)
	}
	return presented, nil
}

// SSHRun runs one command over a session authenticated with auth and verified
// by hostKeyCallback.
//
// A non-zero exit is returned in the result rather than as an error; only a
// failure to establish the session is an error.
func (d Dialer) SSHRun(
	ctx context.Context,
	addr, user string,
	auth []ssh.AuthMethod,
	hostKeyCallback ssh.HostKeyCallback,
	command string,
) (SSHResult, error) {
	cfg := &ssh.ClientConfig{
		User:            user,
		Auth:            auth,
		HostKeyCallback: hostKeyCallback,
	}
	if cfg.HostKeyCallback == nil {
		cfg.HostKeyCallback = ssh.InsecureIgnoreHostKey()
	}

	hsCtx, cancel := context.WithTimeout(ctx, sshTimeout)
	defer cancel()
	conn, err := d.DialContext(hsCtx, "tcp", addr)
	if err != nil {
		return SSHResult{}, fmt.Errorf("dialing %s: %w", addr, err)
	}
	handshake, _ := hsCtx.Deadline()
	_ = conn.SetDeadline(handshake)

	sshConn, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
	if err != nil {
		_ = conn.Close()
		return SSHResult{}, fmt.Errorf("ssh handshake with %s: %w", addr, err)
	}
	if sessionDeadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(sessionDeadline)
	} else {
		_ = conn.SetDeadline(time.Time{})
	}
	client := ssh.NewClient(sshConn, chans, reqs)
	defer func() { _ = client.Close() }()

	session, err := client.NewSession()
	if err != nil {
		return SSHResult{}, fmt.Errorf("opening a session on %s: %w", addr, err)
	}
	defer func() { _ = session.Close() }()

	var stdout, stderr bytes.Buffer
	session.Stdout = &stdout
	session.Stderr = &stderr

	res := SSHResult{}
	if err := session.Run(command); err != nil {
		var exitErr *ssh.ExitError
		if !errors.As(err, &exitErr) {
			return SSHResult{}, fmt.Errorf("running %q on %s: %w", command, addr, err)
		}
		res.ExitCode = exitErr.ExitStatus()
	}
	res.Stdout = stdout.String()
	res.Stderr = stderr.String()
	return res, nil
}
