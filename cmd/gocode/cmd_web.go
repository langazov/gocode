package main

import (
	"context"
	"fmt"
	"net"
	"os"

	"github.com/langazov/gocode-go/internal/browser"
	"github.com/langazov/gocode-go/internal/clix"
	"github.com/langazov/gocode-go/internal/server"
)

// webCommand mirrors WebCommand in cli/cmd/web.ts: start the server and open
// the web interface in a browser.
func webCommand() *clix.Command {
	flags := append([]clix.Flag{}, networkFlags()...)
	return &clix.Command{
		Name:     "web",
		Describe: "start gocode server and open web interface",
		Flags:    flags,
		Run:      runWebCommand,
	}
}

func runWebCommand(a *clix.Args) error {
	if os.Getenv("GOCODE_SERVER_PASSWORD") == "" {
		fmt.Println("!  GOCODE_SERVER_PASSWORD is not set; server is unsecured.")
	}
	listener := listenAddr(networkAddr(a))
	stack, err := bootStackServing(context.Background(), "", listener)
	if err != nil {
		listener.Close()
		return err
	}
	srv := stack.newServer()
	ctx, stop := signalContext()
	defer stop()
	defer stack.Shutdown()
	served := make(chan error, 1)
	go func() { served <- server.ServeUntil(ctx, listener, serverHandler(srv.Mux())) }()

	host, port, _ := net.SplitHostPort(listener.Addr().String())
	if host == "0.0.0.0" {
		localURL := fmt.Sprintf("http://localhost:%s", port)
		fmt.Println("  Local access:      ", localURL)
		for _, ip := range networkIPs() {
			fmt.Printf("  Network access:     http://%s:%s\n", ip, port)
		}
		if a.Bool("mdns") {
			fmt.Printf("  mDNS:               %s:%s\n", a.String("mdns-domain"), port)
		}
		openBrowser(localURL)
	} else {
		url := fmt.Sprintf("http://%s:%s", host, port)
		fmt.Println("  Web interface:     ", url)
		openBrowser(url)
	}

	return <-served
}

func networkIPs() []string {
	var out []string
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return out
	}
	for _, addr := range addrs {
		ipNet, ok := addr.(*net.IPNet)
		if !ok || ipNet.IP.IsLoopback() || ipNet.IP.To4() == nil {
			continue
		}
		out = append(out, ipNet.IP.String())
	}
	return out
}

func openBrowser(url string) {
	_ = browser.Open(url)
}
