package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
)

func TestNewPublicServerSupportsHTTP1AndH2C(t *testing.T) {
	srv := newPublicServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "proto=%s", r.Proto)
	}))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	baseURL := "http://" + ln.Addr().String()

	// HTTP/1.1 client
	h1Transport := &http.Transport{}
	defer h1Transport.CloseIdleConnections()
	h1Client := &http.Client{Transport: h1Transport}
	resp1, err := h1Client.Get(baseURL)
	if err != nil {
		t.Fatalf("HTTP/1.1 request failed: %v", err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	if resp1.ProtoMajor != 1 || string(body1) != "proto=HTTP/1.1" {
		t.Fatalf("unexpected HTTP/1.1 response: proto=%s body=%q", resp1.Proto, body1)
	}

	// HTTP/2 cleartext (H2C) client using Go 1.24 Protocols
	h2cProtocols := new(http.Protocols)
	h2cProtocols.SetUnencryptedHTTP2(true)
	h2cTransport := &http.Transport{Protocols: h2cProtocols}
	defer h2cTransport.CloseIdleConnections()
	h2cClient := &http.Client{Transport: h2cTransport}

	resp2, err := h2cClient.Get(baseURL)
	if err != nil {
		t.Fatalf("H2C request failed: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.ProtoMajor != 2 || string(body2) != "proto=HTTP/2.0" {
		t.Fatalf("unexpected H2C response: proto=%s body=%q", resp2.Proto, body2)
	}
}
