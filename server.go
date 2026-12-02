// RFC https://tools.ietf.org/html/rfc1939
package main

/*
    s3pop-server: An AWS S3 backed POP3 server
	Copyright (C) 2018 James W Matheson
	fractal.mango@gmail.com

    This program is free software: you can redistribute it and/or modify
    it under the terms of the GNU Affero General Public License as
    published by the Free Software Foundation, either version 3 of the
    License, or (at your option) any later version.

    This program is distributed in the hope that it will be useful,
    but WITHOUT ANY WARRANTY; without even the implied warranty of
    MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
    GNU Affero General Public License for more details.

    You should have received a copy of the GNU Affero General Public License
    along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/

import (
	"context"
	_ "embed"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

//go:embed usage.tmpl
var usageTmpl string

func main() {
	flag.Usage = func() { fmt.Print(usageTmpl) }
	configFlag := flag.String("config", "", "Path to the configuration file")
	listenFlag := flag.String("listen", "", "Listener host or IP address")
	portFlag := flag.Int("port", 0, "Listener port")
	hashFlag := flag.Bool("hash-password", false, "Generate a bcrypt hash from stdin and exit")
	flag.Parse()

	if *hashFlag {
		if err := hashPassword(os.Stdin, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}

	cfg, err := loadConfig(*configFlag)
	if err != nil {
		log.Fatal(err)
	}
	if err := cfg.applyListenOverrides(*listenFlag, *portFlag); err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	server, err := buildServer(ctx, cfg)
	if err != nil {
		log.Fatal(err)
	}
	address, err := cfg.address()
	if err != nil {
		log.Fatal(err)
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("S3 POP3 %s (%s, %s) listening on %s", version, commit, date, listener.Addr())
	if err := serve(ctx, listener, server, time.Duration(cfg.ShutdownTimeout)*time.Second); err != nil {
		log.Fatal(err)
	}
}

// Stop accepting clients on shutdown and let existing transactions finish
// within the configured grace period.
func serve(ctx context.Context, listener net.Listener, server *popServer, grace time.Duration) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	closed := make(chan struct{})
	go func() {
		<-ctx.Done()
		_ = listener.Close()
		close(closed)
	}()

	var clients sync.WaitGroup
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() == nil {
				return err
			}
			break
		}
		clients.Add(1)
		go func() {
			defer clients.Done()
			server.handleClient(context.WithoutCancel(ctx), conn)
		}()
	}
	<-closed
	done := make(chan struct{})
	go func() {
		clients.Wait()
		close(done)
	}()
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		log.Print("shutdown grace period expired")
	}
	return nil
}
