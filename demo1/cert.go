package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"math/big"
	"net"
	"slices"
	"time"
)

// A WebTransport client that passes serverCertificateHashes accepts a
// certificate only while it is valid for less than 14 days. The window below
// lasts 13 days and starts at Monday 00:00 UTC: every start within one week
// issues the same certificate, so an exception the user accepted stays valid.
const certLifetime = 13 * 24 * time.Hour

// selfSignedCert issues this start's certificate for localhost, the loopback
// addresses and every address of this host's interfaces.
func selfSignedCert() (cert tls.Certificate, fingerprint string, notAfter time.Time, err error) {
	now := time.Now().UTC()
	from := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	from = from.AddDate(0, 0, -int((from.Weekday()+6)%7))
	until := from.Add(certLifetime)

	seed := sha256.Sum256([]byte("demo1: self-signed certificate key"))
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), seed[:])
	if err != nil {
		return cert, "", notAfter, err
	}

	template := x509.Certificate{
		SerialNumber:          big.NewInt(from.Unix()),
		Subject:               pkix.Name{CommonName: "demo1"},
		NotBefore:             from,
		NotAfter:              until,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost"},
	}
	for _, s := range localIPs() {
		template.IPAddresses = append(template.IPAddresses, net.ParseIP(s))
	}

	// A nil entropy source makes ECDSA signing deterministic (RFC 6979).
	der, err := x509.CreateCertificate(nil, &template, &template, &key.PublicKey, key)
	if err != nil {
		return cert, "", notAfter, err
	}
	sum := sha256.Sum256(der)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		base64.RawStdEncoding.EncodeToString(sum[:]), until, nil
}

// localIPs lists the loopback and global unicast addresses of this host.
func localIPs() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var ips []string
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipnet, ok := addr.(*net.IPNet)
			if !ok || (!ipnet.IP.IsGlobalUnicast() && !ipnet.IP.IsLoopback()) {
				continue
			}
			ips = append(ips, ipnet.IP.String())
		}
	}
	slices.Sort(ips)
	return slices.Compact(ips)
}

// pageHosts lists the host names the page answers on: the one bound to, or
// localhost plus every local address when the listener is a wildcard.
func pageHosts(listenHost string) []string {
	ip := net.ParseIP(listenHost)
	switch {
	case listenHost == "" || ip.IsUnspecified():
		return append([]string{"localhost"}, localIPs()...)
	case ip != nil:
		return []string{listenHost}
	default:
		return []string{listenHost}
	}
}
