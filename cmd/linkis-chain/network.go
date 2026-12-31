package main

import (
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"github.com/P-HOW/linkis/chain"
)

// proxyList reads the addresses of the reverse proxies whose X-Real-IP is
// believed, comma separated.
func proxyList(text string) ([]netip.Addr, error) {
	var proxies []netip.Addr
	for _, part := range strings.Split(text, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		address, err := netip.ParseAddr(part)
		if err != nil {
			return nil, err
		}
		proxies = append(proxies, address)
	}
	return proxies, nil
}

// networkOf is who is asking, as far as a limit goes: an IPv4 address, or the
// /64 an IPv6 host sits in, which is the least any customer is given.
func networkOf(r *http.Request, proxies []netip.Addr) (string, error) {
	peer, err := chain.CallerIP(r, proxies)
	if err != nil {
		return "", err
	}
	if peer.Is4() {
		return peer.String(), nil
	}
	network, err := peer.Prefix(64)
	return network.String(), err
}

// replaceFile writes a file so that a crash leaves either the old one or the
// new one.
func replaceFile(path string, raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(raw); err == nil {
		err = file.Sync()
	}
	if closing := file.Close(); err == nil {
		err = closing
	}
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
