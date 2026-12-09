// This file is part of arduino-router.
//
// SPDX-FileCopyrightText: Arduino s.r.l. and/or its affiliated companies
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"cmp"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/arduino/go-paths-helper"
	"github.com/fsnotify/fsnotify"
	"github.com/spf13/cobra"
	"go.bug.st/cleanup"
	"go.bug.st/f"
	"go.bug.st/serial"

	"github.com/arduino/arduino-router/internal/hciapi"
	"github.com/arduino/arduino-router/internal/monitorapi"
	"github.com/arduino/arduino-router/internal/msgpackrouter"
	networkapi "github.com/arduino/arduino-router/internal/network-api"
	"github.com/arduino/arduino-router/msgpackrpc"
)

// Version will be set a build time with -ldflags
var Version string = "0.0.0-dev"

// Server configuration
type Config struct {
	LogLevel          slog.Level
	ListenTCPAddr     string
	ListenUnixAddr    string
	AfterReadyCommand string
	SerialPortAddr    string
	SerialBaudRate    int
	SerialMaxLatency  int32
	MonitorPortAddr   string
}

func main() {
	var cfg Config
	var verbose bool
	cmd := &cobra.Command{
		Use:  "arduino-router",
		Long: "Arduino router for msgpack RPC service protocol",
		Run: func(cmd *cobra.Command, args []string) {
			if verbose {
				cfg.LogLevel = slog.LevelDebug
			} else {
				cfg.LogLevel = slog.LevelInfo
			}
			if !cmd.Flags().Changed("unix-port") {
				cfg.ListenUnixAddr = cmp.Or(os.Getenv("ARDUINO_ROUTER_SOCKET"), cfg.ListenUnixAddr)
			}
			if err := startRouter(cmd.Context(), cfg); err != nil {
				slog.Error("Failed to start router", "err", err)
				os.Exit(1)
			}
		},
	}
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Enable verbose logging")
	cmd.Flags().StringVarP(&cfg.ListenTCPAddr, "listen-port", "l", "", "Listening port for RPC services")
	cmd.Flags().StringVarP(&cfg.ListenUnixAddr, "unix-port", "u", "/var/run/arduino-router.sock", "Listening port for RPC services")
	cmd.Flags().StringVar(&cfg.AfterReadyCommand, "after-ready", "", "Execute a command after the router is ready)")
	cmd.Flags().StringVarP(&cfg.SerialPortAddr, "serial-port", "p", "", "Serial port address")
	cmd.Flags().IntVarP(&cfg.SerialBaudRate, "serial-baudrate", "b", 115200, "Serial port baud rate")
	cmd.Flags().Int32Var(&cfg.SerialMaxLatency, "serial-max-cpu-latency-us", -1,
		"Highest wake-up latency allowed to the CPU serving the serial port's interrupt while a client is connected, in microseconds (negative: no limit)")
	cmd.Flags().StringVarP(&cfg.MonitorPortAddr, "monitor-port", "m", "127.0.0.1:7500", "Listening port for MCU monitor proxy")
	cmd.AddCommand(&cobra.Command{
		Use:  "version",
		Long: "Print version information",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Println("Arduino Router " + Version)
		},
	})

	ctx, _ := cleanup.InterruptableContext(context.Background())
	if err := cmd.ExecuteContext(ctx); err != nil {
		slog.Error("Error executing command.", "error", err)
	}
}

type MsgpackDebugStream struct {
	Upstream io.ReadWriteCloser
	Name     string
}

func (d *MsgpackDebugStream) Read(p []byte) (n int, err error) {
	n, err = d.Upstream.Read(p)
	if err != nil {
		slog.Debug("Read error from "+d.Name, "err", err)
	} else {
		slog.Debug("Read from "+d.Name, "data", hex.EncodeToString(p[:n]))
	}
	return n, err
}

func (d *MsgpackDebugStream) Write(p []byte) (n int, err error) {
	n, err = d.Upstream.Write(p)
	if err != nil {
		slog.Debug("Write error to "+d.Name, "err", err)
	} else {
		slog.Debug("Write to  "+d.Name, "data", hex.EncodeToString(p[:n]))
	}
	return n, err
}

func (d *MsgpackDebugStream) Close() error {
	return d.Upstream.Close()
}

// cpuLatencyLimit returns limit, which keeps the CPU serving the interrupt of
// serialPort out of idle states slower to wake than maxUs, so that the receiver
// is served before its FIFO overflows (on), or lifts the limit (off). It writes
// the CPU's PM QoS resume latency under root. A negative maxUs changes nothing.
func cpuLatencyLimit(root, serialPort string, maxUs int32) (limit func(on bool)) {
	var file string
	return func(on bool) {
		if maxUs < 0 || serialPort == "" {
			return
		}
		value := "0" // no constraint, the kernel default
		if on {
			var cpu int
			irq, err := readInt(filepath.Join(root, "sys/class/tty", filepath.Base(serialPort), "irq"))
			if err == nil {
				// A list such as "0-3" fails: it does not tell which CPU takes the interrupt.
				cpu, err = readInt(filepath.Join(root, fmt.Sprintf("proc/irq/%d/effective_affinity_list", irq)))
			}
			if err != nil {
				slog.Warn("CPU latency limit not set", "serial", serialPort, "err", err)
				return
			}
			file = filepath.Join(root, fmt.Sprintf("sys/devices/system/cpu/cpu%d/power/pm_qos_resume_latency_us", cpu))
			value = strconv.Itoa(int(maxUs))
			if maxUs == 0 {
				value = "n/a" // no latency at all
			}
		}
		if file == "" {
			return
		}
		if err := os.WriteFile(file, []byte(value), 0); err != nil {
			slog.Warn("CPU latency limit not changed", "file", file, "err", err)
			return
		}
		slog.Info("CPU latency limit", "file", file, "value", value)
	}
}

// readInt reads a kernel attribute holding one integer.
func readInt(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return -1, err
	}
	return strconv.Atoi(strings.TrimSpace(string(data)))
}

// clientGate keeps limit on while at least one of the connections it accepts
// is open.
type clientGate struct {
	mu      sync.Mutex
	clients int
	limit   func(on bool)
}

// accept hands conn to router, turning the limit on for the first open
// connection and off when the last one is dropped.
func (g *clientGate) accept(router *msgpackrouter.Router, conn io.ReadWriteCloser) {
	g.add(1)
	done := router.Accept(conn)
	go func() {
		<-done
		g.add(-1)
	}()
}

func (g *clientGate) add(delta int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.clients += delta
	if g.clients == 0 || g.clients == delta {
		g.limit(g.clients > 0)
	}
}

// stop turns the limit off for good.
func (g *clientGate) stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.limit(false)
	g.limit = func(bool) {}
}

func startRouter(ctx context.Context, cfg Config) error {
	slog.SetLogLoggerLevel(cfg.LogLevel)

	// The CPU latency limit is held only while at least one client (an app) is connected.
	latency := &clientGate{limit: cpuLatencyLimit("/", cfg.SerialPortAddr, cfg.SerialMaxLatency)}

	var listeners []net.Listener

	// Open listening TCP socket
	if cfg.ListenTCPAddr != "" {
		if l, err := net.Listen("tcp", cfg.ListenTCPAddr); err != nil {
			return fmt.Errorf("failed to listen on TCP port %s: %w", cfg.ListenTCPAddr, err)
		} else {
			slog.Info("Listening on TCP socket", "listen_addr", cfg.ListenTCPAddr)
			listeners = append(listeners, l)
		}
	}

	// Open listening UNIX socket
	if cfg.ListenUnixAddr != "" {
		_ = os.Remove(cfg.ListenUnixAddr) // Remove the socket file if it exists
		if l, err := net.Listen("unix", cfg.ListenUnixAddr); err != nil {
			return fmt.Errorf("failed to listen on UNIX socket %s: %w", cfg.ListenUnixAddr, err)
		} else {
			slog.Info("Listening on Unix socket", "listen_addr", cfg.ListenUnixAddr)
			listeners = append(listeners, l)
		}

		// Allow members of the `arduino-router` group to access a socket file owned by `root`
		if err := os.Chmod(cfg.ListenUnixAddr, 0660); err != nil {
			return err
		}
		if grp, err := user.LookupGroup("arduino-router"); err != nil {
			slog.Warn("Group arduino-router not found, unix socket group ownership not changed", "err", err)
		} else if gid, err := strconv.Atoi(grp.Gid); err != nil {
			return fmt.Errorf("invalid gid for group arduino-router: %w", err)
		} else if err := os.Chown(cfg.ListenUnixAddr, -1, gid); err != nil {
			return fmt.Errorf("failed to change group of unix socket %s: %w", cfg.ListenUnixAddr, err)
		}
	}

	// Run router
	router := msgpackrouter.New()

	// Register TCP network API methods
	networkapi.Register(router)

	// Register HCI API methods
	hciapi.Register(router)

	// Register monitor version API methods
	if err := router.RegisterMethod("$/version", func(_ *msgpackrpc.Connection, _ []any, res msgpackrouter.RouterResponseHandler) {
		res(Version, nil)
	}); err != nil {
		slog.Error("Failed to register version API", "err", err)
	}

	// Register monitor API methods
	if err := monitorapi.Register(router, cfg.MonitorPortAddr); err != nil {
		slog.Error("Failed to register monitor API", "err", err)
	}

	// Open serial port if specified
	if cfg.SerialPortAddr != "" {
		var serialLock sync.Mutex
		var serialOpened = sync.NewCond(&serialLock)
		var serialClosed = sync.NewCond(&serialLock)
		var serialCloseSignal = make(chan struct{})
		err := router.RegisterMethod("$/serial/open", func(_ *msgpackrpc.Connection, params []any, res msgpackrouter.RouterResponseHandler) {
			if len(params) != 1 {
				res(nil, []any{1, "Invalid number of parameters"})
				return
			}
			address, ok := params[0].(string)
			if !ok {
				res(nil, []any{1, "Invalid parameter type"})
				return
			}
			slog.Info("Request for opening serial port", "serial", address)
			if address != cfg.SerialPortAddr {
				res(nil, []any{1, "Invalid serial port address"})
				return
			}
			serialOpened.L.Lock()
			if serialCloseSignal == nil { // check if already opened
				serialCloseSignal = make(chan struct{})
				serialOpened.Broadcast()
			}
			serialOpened.L.Unlock()
			res(true, nil)
		})
		f.Assert(err == nil, "Failed to register $/serial/open method")
		err = router.RegisterMethod("$/serial/close", func(_ *msgpackrpc.Connection, params []any, res msgpackrouter.RouterResponseHandler) {
			if len(params) != 1 {
				res(nil, []any{1, "Invalid number of parameters"})
				return
			}
			address, ok := params[0].(string)
			if !ok {
				res(nil, []any{1, "Invalid parameter type"})
				return
			}
			slog.Info("Request for closing serial port", "serial", address)
			if address != cfg.SerialPortAddr {
				res(nil, []any{1, "Invalid serial port address"})
				return
			}
			serialClosed.L.Lock()
			if serialCloseSignal != nil { // check if already closed
				close(serialCloseSignal)
				serialCloseSignal = nil
				serialClosed.Wait()
			}
			serialClosed.L.Unlock()
			res(true, nil)
		})
		f.Assert(err == nil, "Failed to register $/serial/close method")
		go func() {
			for {
				serialOpened.L.Lock()
				for serialCloseSignal == nil {
					serialClosed.Broadcast()
					serialOpened.Wait()
				}
				close := serialCloseSignal
				serialOpened.L.Unlock()

				slog.Debug("Opening serial connection", "serial", cfg.SerialPortAddr)
				serialPort, err := serial.Open(cfg.SerialPortAddr, &serial.Mode{
					BaudRate: cfg.SerialBaudRate,
					DataBits: 8,
					StopBits: serial.OneStopBit,
					Parity:   serial.NoParity,
				})
				if err != nil {
					slog.Debug("Failed to open serial port. Wait for it...", "serial", cfg.SerialPortAddr, "err", err)
					if err := waitForPort(ctx, cfg.SerialPortAddr); err != nil {
						slog.Error("Failed to wait for serial port", "serial", cfg.SerialPortAddr, "err", err)
						time.Sleep(5 * time.Second) // avoid busy loop in case of repeated failures
					}
					continue
				}
				slog.Info("Opened serial connection", "serial", cfg.SerialPortAddr)
				wr := &MsgpackDebugStream{Name: cfg.SerialPortAddr, Upstream: serialPort}

				// wait for the close command from RPC or for a failure of the serial port (routerExit)
				routerExit := router.Accept(wr)
				select {
				case <-routerExit:
					slog.Debug("Serial port failed connection")
				case <-close:
				}

				// in any case, wait for the router to drop the connection
				wr.Close()
				serialPort.Close()
				<-routerExit
			}
		}()
	}

	// Wait for incoming connections on all listeners
	for _, l := range listeners {
		go func() {
			for {
				conn, err := l.Accept()
				if err != nil {
					slog.Error("Failed to accept connection", "err", err)
					break
				}

				slog.Info("Accepted connection", "addr", conn.RemoteAddr())
				latency.accept(router, conn)
			}
		}()
	}

	if cfg.AfterReadyCommand != "" {
		go func() {
			// #nosec G204
			p, err := paths.NewProcess(nil, "sh", "-c", cfg.AfterReadyCommand)
			if err != nil {
				slog.Error("Failed to create process for after-ready command", "command", cfg.AfterReadyCommand, "err", err)
				return
			}
			p.RedirectStderrTo(io.Discard)
			p.RedirectStdoutTo(io.Discard)
			if err := p.Run(); err != nil {
				slog.Error("Failed to start after-ready command", "command", cfg.AfterReadyCommand, "err", err)
				return
			}
			slog.Info("Executed after-ready command successfully", "command", cfg.AfterReadyCommand)
		}()
	}

	// Sleep forever until interrupted
	signalChan := make(chan os.Signal, 1)
	signal.Notify(signalChan, os.Interrupt, syscall.SIGTERM)
	<-signalChan

	// Perform graceful shutdown
	latency.stop()
	for _, l := range listeners {
		slog.Info("Closing listener", "addr", l.Addr())
		if err := l.Close(); err != nil {
			slog.Error("Failed to close listener", "err", err)
		}
	}

	return nil
}

func waitForPort(ctx context.Context, waitPort string) error {
	target := filepath.Clean(waitPort)

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer watcher.Close()

	// add nearest existing ancestor directory to the watcher
	dir := filepath.Dir(target)
	for {
		if _, err := os.Stat(dir); err == nil {
			break
		}
		p := filepath.Dir(dir)
		if p == dir {
			return fmt.Errorf("no existing ancestor directory for %s", target)
		}
		dir = p
	}
	if err := watcher.Add(dir); err != nil {
		return err
	}

	for {
		if _, err := os.Lstat(target); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-watcher.Errors:
			return err
		case ev := <-watcher.Events:
			if ev.Op&fsnotify.Create != 0 {
				// add new directory to the watcher
				if info, err := os.Stat(ev.Name); err == nil && info.IsDir() {
					_ = watcher.Add(ev.Name)
				}
			}
		}
	}
}
