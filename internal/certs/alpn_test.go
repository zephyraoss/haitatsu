package certs

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"testing"
	"time"
)

func TestWithALPNNegotiatesMailProtocol(t *testing.T) {
	for _, protocol := range []string{"imap", "smtp"} {
		t.Run(protocol, func(t *testing.T) {
			sharedConfig := &tls.Config{
				Certificates: []tls.Certificate{selfSignedCertificate(t)},
				NextProtos:   []string{"h2", "http/1.1", "acme-tls/1"},
			}
			serverConfig := WithALPN(sharedConfig, protocol)

			if len(sharedConfig.NextProtos) != 3 {
				t.Fatalf("shared config was mutated: %v", sharedConfig.NextProtos)
			}

			clientConn, serverConn := net.Pipe()
			defer clientConn.Close()
			defer serverConn.Close()

			serverErr := make(chan error, 1)
			go func() {
				serverErr <- tls.Server(serverConn, serverConfig).Handshake()
			}()

			client := tls.Client(clientConn, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{protocol}})
			if err := client.Handshake(); err != nil {
				t.Fatalf("client handshake: %v", err)
			}
			if err := <-serverErr; err != nil {
				t.Fatalf("server handshake: %v", err)
			}
			if got := client.ConnectionState().NegotiatedProtocol; got != protocol {
				t.Fatalf("negotiated protocol = %q, want %q", got, protocol)
			}
		})
	}
}

func TestWithALPNLeavesNilConfigNil(t *testing.T) {
	if WithALPN(nil, "smtp") != nil {
		t.Fatal("expected nil config to stay nil")
	}
}

func selfSignedCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "imap.test"},
		DNSNames:     []string{"imap.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}
