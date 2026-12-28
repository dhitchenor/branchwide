package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

// appName is the name shown on the opening screen and everywhere else in the
// page. Saved settings and the repository cache are kept in folders called
// "branchwide"
const appName = "Branchwide"

// Set by the release build.
var version = "dev"

func main() {
	// git and ssh run this same binary to ask for a login; see session in git.go.
	if os.Getenv(askpassEnv) != "" {
		os.Exit(askpass())
	}
	port := flag.Int("port", 0, "port to listen on (default: any free port)")
	noBrowser := flag.Bool("no-browser", false, "print the address instead of opening it")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println("branchwide", version)
		return
	}
	if err := run(*port, !*noBrowser); err != nil {
		fmt.Fprintln(os.Stderr, "branchwide:", err)
		os.Exit(1)
	}
}

func run(port int, browser bool) error {
	if _, err := exec.LookPath("git"); err != nil {
		return errors.New("the git program is needed but was not found on your PATH")
	}
	configDir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "branchwide-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)

	app, err := NewApp(filepath.Join(configDir, "branchwide"), filepath.Join(cacheDir, "branchwide"), tmp)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return err
	}
	quit := make(chan struct{}, 1)
	web := NewServer(app, ln.Addr().String(), func() {
		select {
		case quit <- struct{}{}:
		default:
		}
	})
	srv := &http.Server{Handler: web, ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()

	address := web.URL()
	fmt.Printf("%s is running at %s\nPress Ctrl+C to stop it.\n", appName, address)
	if browser {
		if err := openBrowser(address); err != nil {
			fmt.Println("Could not open a browser; open the address above yourself.")
		}
	}

	stop, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	select {
	case err := <-served:
		return err
	case <-quit:
	case <-stop.Done():
		cancel() // a second Ctrl+C now kills the process instead of waiting
	}
	// Allows a push to finish, that is under way; so its result isn't left unknown.
	ctx, done := context.WithTimeout(context.Background(), 30*time.Second)
	defer done()
	_ = srv.Shutdown(ctx)
	return nil
}

func openBrowser(address string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", address)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", address)
	default:
		cmd = exec.Command("xdg-open", address)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}
