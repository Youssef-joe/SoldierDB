package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Youssef-joe/SoldierDB/engine/db"
	"github.com/Youssef-joe/SoldierDB/engine/server"
	"github.com/Youssef-joe/SoldierDB/engine/sql"
)

// serve runs the server until SIGINT or SIGTERM.
func serve(args []string) (err error) {
	flags := flag.NewFlagSet("soldierdb serve", flag.ExitOnError)
	dbFlag := flags.String("db", "", "path to the database file (default $SOLDIERDB_DB, else ~/.soldierdb/soldierdb.db)")
	listen := flags.String("listen", "127.0.0.1:5433", "address to listen on")
	usersFile := flags.String("users", "", "file with the accounts, one line of \"soldierdb passwd\" each")
	cert := flags.String("tls-cert", "", "TLS certificate file (PEM); makes TLS mandatory")
	key := flags.String("tls-key", "", "TLS private key file (PEM)")
	insecure := flags.Bool("insecure", false, "allow other machines to connect without a password or without TLS")
	wal := flags.Bool("wal", true, "keep a write-ahead log, which lets commits share a sync")
	maxConns := flags.Int("max-connections", 100, "limit of simultaneous connections")
	idle := flags.Duration("idle-timeout", 30*time.Minute, "close connections that are silent for this long")
	txIdle := flags.Duration("tx-idle-timeout", 5*time.Minute, "the same inside a transaction")
	grace := flags.Duration("grace", 10*time.Second, "how long transactions may take to finish on shutdown")
	_ = flags.Parse(args)
	if flags.NArg() > 0 {
		return fmt.Errorf("serve: unexpected argument %q", flags.Arg(0))
	}

	opts := server.Options{MaxConnections: *maxConns, IdleTimeout: *idle, TxIdleTimeout: *txIdle, Log: log.New(os.Stderr, "", log.LstdFlags)}
	if *usersFile != "" {
		f, err := os.Open(*usersFile)
		if err != nil {
			return err
		}
		opts.Users, err = server.ReadUsers(f)
		f.Close()
		if err != nil {
			return err
		}
		if len(opts.Users) == 0 {
			return fmt.Errorf("serve: %s has no accounts", *usersFile)
		}
	}
	if (*cert == "") != (*key == "") {
		return errors.New("serve: -tls-cert and -tls-key belong together")
	}
	if *cert != "" {
		pair, err := tls.LoadX509KeyPair(*cert, *key)
		if err != nil {
			return err
		}
		opts.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	}
	if !*insecure && !isLoopback(*listen) && (opts.Users == nil || opts.TLS == nil) {
		return fmt.Errorf("serve: other machines can reach %s, so -users, -tls-cert and -tls-key are required (or -insecure)", *listen)
	}

	path, err := resolveDBPath(*dbFlag)
	if err != nil {
		return err
	}
	engine, err := sql.OpenWithOptions(path, db.Options{WAL: *wal})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, engine.Close()) }()
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}

	s := server.New(engine, opts)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	opts.Log.Printf("serving %s on %s", path, l.Addr())
	if opts.Users == nil {
		opts.Log.Printf("warning: no -users file, anybody who can reach the port has full access")
	}
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	stop() // a second signal ends the process at once
	opts.Log.Printf("shutting down")
	deadline, cancel := context.WithTimeout(context.Background(), *grace)
	defer cancel()
	if s.Shutdown(deadline) != nil {
		opts.Log.Printf("some transactions did not finish in time and were rolled back")
	}
	return nil
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// passwd reads a password and prints the account line for the user file.
func passwd(args []string) error {
	if len(args) != 1 || args[0] == "" || strings.HasPrefix(args[0], "-") {
		return errors.New("usage: soldierdb passwd USER >> users.txt")
	}
	if strings.ContainsAny(args[0], ":\n") || strings.HasPrefix(args[0], "#") {
		return errors.New("passwd: a user name cannot contain a colon or start with #")
	}
	in := bufio.NewReader(os.Stdin)
	ask := func(prompt string) (string, error) {
		if isTerminal(os.Stdin) {
			fmt.Fprint(os.Stderr, prompt)
			if _, err := stty(os.Stdin, "-echo"); err != nil {
				return "", fmt.Errorf("passwd: cannot hide the input: %w", err)
			}
			defer func() {
				_, _ = stty(os.Stdin, "echo")
				fmt.Fprintln(os.Stderr)
			}()
		}
		line, err := in.ReadString('\n')
		if err != nil && !(errors.Is(err, io.EOF) && line != "") {
			return "", err
		}
		return strings.TrimRight(line, "\r\n"), nil
	}
	password, err := ask("Password: ")
	if err != nil {
		return err
	}
	if isTerminal(os.Stdin) {
		again, err := ask("Again: ")
		if err != nil {
			return err
		}
		if again != password {
			return errors.New("passwd: the passwords differ")
		}
	}
	hash, err := server.HashPassword(password)
	if err != nil {
		return err
	}
	fmt.Printf("%s:%s\n", args[0], hash)
	return nil
}
