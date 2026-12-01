// Command tsmux routes developer traffic across any number of isolated
// Tailscale tailnets at once.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"golang.org/x/net/proxy"

	"github.com/NorthIsUp/tsmux/internal/tsmux"
)

var (
	cfgPath    string
	outputJSON bool
	verbose    bool
	version    = "dev"
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("tsmux: ")
	// Linked as `tailscale`, so tools that expect the Tailscale CLI find one.
	if filepath.Base(os.Args[0]) == "tailscale" {
		if err := runTailscale(context.Background(), os.Args[1:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := root().Execute(); err != nil {
		log.Fatal(err)
	}
}

func root() *cobra.Command {
	c := &cobra.Command{
		Use:           "tsmux",
		Short:         "Route developer traffic across isolated Tailscale tailnets",
		SilenceUsage:  true,
		SilenceErrors: false,
	}
	c.PersistentFlags().StringVar(&cfgPath, "config", "", "config file path")
	c.PersistentFlags().BoolVarP(&outputJSON, "json", "j", false, "emit JSON")
	c.PersistentFlags().BoolVarP(&verbose, "verbose", "v", false, "enable debug logging")
	c.AddCommand(cmdInit(), cmdUp(), cmdDown(), cmdStatus(), cmdTest(), cmdProfile(), cmdPAC(),
		cmdEnv(), cmdRun(), cmdConnect(), cmdTunnel(), cmdDNS(), cmdSSH(), cmdSCP(), cmdExpiry(), cmdDoctor(), cmdVersion(), cmdTailscale())
	return c
}

// load prefers the Mac app's tailnets while the app is running and no
// --config was given: they live in its network extension, not a file here.
func load() (*tsmux.Config, error) {
	if cfgPath == "" {
		if cfg, err := tsmux.LoadFromApp(); err == nil {
			return cfg, nil
		}
	}
	return tsmux.Load(cfgPath)
}

// loadDaemon is load for commands that start or stop a daemon or point the
// system proxy at it, none of which apply to the app's tailnets.
func loadDaemon() (*tsmux.Config, error) {
	cfg, err := load()
	if err == nil && cfg.FromApp() {
		return nil, errors.New("the TSMux app runs these tailnets; turn them on and off in the app")
	}
	return cfg, err
}

// loadOrDefault treats "no config file yet" as an empty config, so the GUI's
// launch probe and the first `profile add` do not have to special-case it.
func loadOrDefault() (*tsmux.Config, error) {
	cfg, err := load()
	if errors.Is(err, os.ErrNotExist) {
		return tsmux.Default(), nil
	}
	return cfg, err
}

func emit(v any, plain func()) {
	if outputJSON {
		e := json.NewEncoder(os.Stdout)
		e.SetIndent("", "  ")
		e.Encode(v)
		return
	}
	plain()
}

// --- init -------------------------------------------------------------------

func cmdInit() *cobra.Command {
	var force bool
	c := &cobra.Command{
		Use:   "init",
		Short: "Write a starter config",
		RunE: func(cmd *cobra.Command, _ []string) error {
			path := cfgPath
			if path == "" {
				path = tsmux.DefaultPath()
			}
			if _, err := os.Stat(path); err == nil && !force {
				return fmt.Errorf("%s already exists (use --force)", path)
			}
			cfg := tsmux.Default()
			cfg.Profiles["example"] = &tsmux.Profile{
				DisplayName: "Example tailnet",
				Suffixes:    []string{".example.ts.net"},
				MatchRoot:   true,
				AuthKeyEnv:  "TSMUX_EXAMPLE_AUTHKEY",
			}
			if err := cfg.Normalize(); err != nil {
				return err
			}
			if err := cfg.Save(path); err != nil {
				return err
			}
			fmt.Printf("wrote %s\n", path)
			return nil
		},
	}
	c.Flags().BoolVar(&force, "force", false, "overwrite existing config")
	return c
}

// --- up ---------------------------------------------------------------------

func cmdUp() *cobra.Command {
	var applyProxy bool
	c := &cobra.Command{
		Use:   "up",
		Short: "Start every tailnet profile, the router, and the PAC server",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadDaemon()
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			m := tsmux.NewManager(cfg, verbose)
			if err := m.Start(ctx); err != nil {
				return err
			}
			defer m.Close()

			token, err := tsmux.NewAPIToken()
			if err != nil {
				return fmt.Errorf("api token: %w", err)
			}
			closeAll, err := tsmux.Serve(cfg, m, cfg.LocalHandler(m, token))
			if err != nil {
				return err
			}
			defer closeAll()
			if err := cfg.WriteAPIToken(token); err != nil {
				return fmt.Errorf("api token: %w", err)
			}
			m.OnStop(stop)

			if applyProxy {
				if err := cfg.ApplySystemProxy(); err != nil {
					return err
				}
				log.Printf("system proxy -> %s", cfg.PACURL())
				defer func() {
					if err := cfg.RestoreSystemProxy(); err != nil {
						log.Printf("restore system proxy: %v", err)
					} else {
						log.Print("system proxy restored")
					}
				}()
			}

			log.Print("ready; ctrl-c to stop")
			<-ctx.Done()
			log.Print("shutting down")
			return nil
		},
	}
	c.Flags().BoolVar(&applyProxy, "system-proxy", false, "point the system proxy at the PAC file, and restore it on exit")
	return c
}

func cmdDown() *cobra.Command {
	return &cobra.Command{
		Use: "down", Short: "Stop the running tsmux daemon",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := loadDaemon()
			if err != nil {
				return err
			}
			if err := cfg.Shutdown(); err != nil {
				return err
			}
			// Wait for the listener to actually go away: callers stop the
			// daemon in order to do something that needs it gone.
			for i := 0; i < 60; i++ {
				if _, err := cfg.FetchStatus(); errors.Is(err, tsmux.ErrDaemonDown) {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			fmt.Println("stopped")
			return nil
		},
	}
}

// --- status / test ----------------------------------------------------------

func cmdStatus() *cobra.Command {
	var standalone bool
	c := &cobra.Command{
		Use:   "status",
		Short: "Show every profile's tailnet status",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := load()
			if err != nil {
				return err
			}
			st, err := fetchStatus(cmd.Context(), cfg, standalone)
			if err != nil {
				return err
			}
			emit(st, func() {
				w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
				fmt.Fprintln(w, "PROFILE\tSTATE\tADDRESS\tPEERS\tHTTP PROXY\tSUFFIXES")
				for _, s := range st {
					note := s.Self
					if s.AuthURL != "" {
						note = "login: " + s.AuthURL
					}
					if s.TailnetLock != nil && s.TailnetLock.LockedOut {
						note = "locked out, an admin runs: " + s.TailnetLock.SignCommand
					}
					fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\n",
						s.Profile, s.State, note, s.Peers, s.HTTPProxy, strings.Join(s.Suffixes, " "))
				}
				w.Flush()
			})
			return nil
		},
	}
	c.Flags().BoolVar(&standalone, "standalone", false, "start nodes locally if no daemon is running")
	return c
}

// fetchStatus asks the running daemon first; starting our own nodes here would
// contend for the same state directories, so standalone mode is opt-in.
func fetchStatus(ctx context.Context, cfg *tsmux.Config, standalone bool) ([]tsmux.Status, error) {
	st, err := cfg.FetchStatus()
	if !errors.Is(err, tsmux.ErrDaemonDown) || !standalone {
		return st, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	m := tsmux.NewManager(cfg, verbose)
	if err := m.Start(ctx); err != nil {
		return nil, err
	}
	defer m.Close()
	return m.Status(ctx), nil
}

func cmdTest() *cobra.Command {
	return &cobra.Command{
		Use:   "test <host>",
		Short: "Show which profile owns a hostname",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			cfg, err := load()
			if err != nil {
				return err
			}
			m, err := cfg.FetchRoute(args[0])
			if errors.Is(err, tsmux.ErrDaemonDown) {
				m, err = cfg.Route(args[0])
			}
			if err != nil {
				return err
			}
			emit(map[string]string{
				"host": args[0], "profile": m.Profile.Name, "reason": m.Reason,
				"http_proxy": fmt.Sprintf("127.0.0.1:%d", m.Profile.HTTPPort),
			}, func() {
				fmt.Printf("%s -> %s (%s) via 127.0.0.1:%d\n", args[0], m.Profile.Name, m.Reason, m.Profile.HTTPPort)
			})
			return nil
		},
	}
}

// --- profile ----------------------------------------------------------------

func cmdProfile() *cobra.Command {
	c := &cobra.Command{Use: "profile", Short: "Manage tailnet profiles"}

	c.AddCommand(&cobra.Command{
		Use: "list", Short: "List configured profiles",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := loadOrDefault()
			if err != nil {
				return err
			}
			// Always a JSON array, never null: the GUI's launch probe reads
			// [] as "first run".
			list := append([]*tsmux.Profile{}, cfg.Ordered()...)
			emit(list, func() {
				w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
				fmt.Fprintln(w, "PROFILE\tHOSTNAME\tHTTP\tSOCKS5\tSUFFIXES")
				for _, p := range cfg.Ordered() {
					fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%s\n", p.Name, p.Hostname, p.HTTPPort, p.SOCKSPort, strings.Join(p.Suffixes, " "))
				}
				w.Flush()
			})
			return nil
		},
	})

	var suffixes []string
	var control, authEnv, displayName string
	var matchRoot bool
	add := &cobra.Command{
		Use: "add <name>", Short: "Add a profile to the config", Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			cfg, err := loadOrDefault()
			if err != nil {
				return err
			}
			if cfg.FromApp() {
				if len(suffixes) > 0 || authEnv != "" || matchRoot {
					return errors.New("the TSMux app takes only --display-name and --control-url")
				}
				if _, err := cfg.EditInApp("/profiles/add", tsmux.ProfileEdit{
					Name: args[0], DisplayName: displayName, ControlURL: control,
				}); err != nil {
					return err
				}
				emit(map[string]string{"added": args[0]}, func() {
					fmt.Printf("added %s to the TSMux app; sign in from its menu\n", args[0])
				})
				return nil
			}
			if _, ok := cfg.Profiles[args[0]]; ok {
				return fmt.Errorf("profile %q already exists", args[0])
			}
			cfg.Profiles[args[0]] = &tsmux.Profile{
				DisplayName: displayName, Suffixes: suffixes,
				ControlURL: control, AuthKeyEnv: authEnv, MatchRoot: matchRoot,
			}
			if err := cfg.Normalize(); err != nil {
				return err
			}
			path := cfg.Path()
			if path == "" {
				path = tsmux.DefaultPath()
			}
			if err := cfg.Save(path); err != nil {
				return err
			}
			p := cfg.Profiles[args[0]]
			emit(p, func() {
				fmt.Printf("added %s (http 127.0.0.1:%d, socks5 127.0.0.1:%d) to %s\n", args[0], p.HTTPPort, p.SOCKSPort, path)
			})
			return nil
		},
	}
	add.Flags().StringVar(&displayName, "display-name", "", "human-readable name for the GUI")
	add.Flags().StringSliceVar(&suffixes, "suffix", nil, "DNS suffix this tailnet owns, repeatable; omit it and tsmux learns it at first login")
	add.Flags().StringVar(&control, "control-url", "", "custom control server (Headscale)")
	add.Flags().StringVar(&authEnv, "auth-key-env", "", "env var holding an auth key")
	add.Flags().BoolVar(&matchRoot, "match-root", false, "claim bare single-label hostnames")
	c.AddCommand(add)

	var purge bool
	rm := &cobra.Command{
		Use: "rm <name>", Short: "Remove a profile from the config", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := load()
			if err != nil {
				return err
			}
			if _, ok := cfg.Profiles[args[0]]; !ok {
				return fmt.Errorf("no profile %q", args[0])
			}
			// The app always logs out and deletes the login: nothing else can
			// reach its extension's state to clean up later.
			if cfg.FromApp() {
				warning, err := cfg.EditInApp("/profiles/remove", tsmux.ProfileEdit{Name: args[0]})
				if err != nil {
					return err
				}
				out := map[string]any{"removed": args[0], "purged": true}
				if warning != "" {
					out["warning"] = warning
				}
				emit(out, func() {
					fmt.Printf("removed %s from the TSMux app (logged out)\n", args[0])
					if warning != "" {
						fmt.Fprintf(os.Stderr, "warning: %s\n", warning)
					}
				})
				return nil
			}
			// The daemon holds the state dir open; removing it underneath a
			// live node leaves a node with nowhere to write.
			if err := cfg.RefuseIfRunning(args[0]); err != nil {
				return err
			}
			dir := cfg.StateDir(args[0])
			p := cfg.Profiles[args[0]]
			// Purge before saving: a purge cut short (a GUI timeout, a locked
			// dir) then leaves the profile in the config to retry, not orphaned
			// credentials nothing points at.
			var warning string
			if purge {
				warning, err = tsmux.PurgeState(cmd.Context(), dir, func(ctx context.Context) error {
					return tsmux.LogoutStopped(ctx, p, dir)
				})
				if err != nil {
					return err
				}
			}
			delete(cfg.Profiles, args[0])
			if err := cfg.Normalize(); err != nil {
				return err
			}
			if err := cfg.Save(cfg.Path()); err != nil {
				return err
			}
			out := map[string]any{"removed": args[0], "state_dir": dir, "purged": purge}
			if warning != "" {
				out["warning"] = warning
			}
			emit(out, func() {
				if purge && warning != "" {
					fmt.Printf("removed %s (state dir %s deleted)\n", args[0], dir)
					fmt.Fprintf(os.Stderr, "warning: %s\n", warning)
					return
				}
				if purge {
					fmt.Printf("removed %s (logged out, state dir %s deleted)\n", args[0], dir)
					return
				}
				fmt.Printf("removed %s; its login is still saved in %s and the device stays registered (use --purge to log out and delete it)\n", args[0], dir)
			})
			return nil
		},
	}
	rm.Flags().BoolVar(&purge, "purge", false, "also log the device out and delete its saved tailnet credentials")
	c.AddCommand(rm)

	var renameDisplay string
	rename := &cobra.Command{
		Use: "rename <name> [new-name]", Short: "Rename a profile, keeping its login",
		Args: cobra.RangeArgs(1, 2),
		RunE: func(_ *cobra.Command, args []string) error {
			cfg, err := load()
			if err != nil {
				return err
			}
			newName := args[0]
			if len(args) == 2 {
				newName = args[1]
			}
			if cfg.FromApp() {
				display := renameDisplay
				if display == "" && cfg.Profiles[args[0]] != nil {
					display = cfg.Profiles[args[0]].DisplayName
				}
				if _, err := cfg.EditInApp("/profiles/rename", tsmux.ProfileEdit{
					Name: args[0], NewName: newName, DisplayName: display,
				}); err != nil {
					return err
				}
				emit(map[string]string{"renamed": args[0], "to": newName}, func() {
					fmt.Printf("renamed %s to %s in the TSMux app\n", args[0], newName)
				})
				return nil
			}
			// Same reason as rm: the daemon holds the state dir open.
			if newName != args[0] {
				if err := cfg.RefuseIfRunning(args[0]); err != nil {
					return err
				}
			}
			if err := cfg.RenameProfile(args[0], newName, renameDisplay); err != nil {
				return err
			}
			if err := cfg.Normalize(); err != nil {
				return err
			}
			if err := cfg.Save(cfg.Path()); err != nil {
				return err
			}
			p := cfg.Profiles[newName]
			emit(p, func() { fmt.Printf("renamed %s to %s (%s)\n", args[0], newName, p.DisplayName) })
			return nil
		},
	}
	rename.Flags().StringVar(&renameDisplay, "display-name", "", "human-readable name for the GUI")
	c.AddCommand(rename)

	c.AddCommand(cmdProfileSet(), cmdProfileRouteIP())

	c.AddCommand(&cobra.Command{
		Use: "move <name> <position>", Short: "Reorder a profile; position 1 is the one a bare `tailscale` uses",
		Args: cobra.ExactArgs(2),
		RunE: func(_ *cobra.Command, args []string) error {
			pos, err := strconv.Atoi(args[1])
			if err != nil {
				return fmt.Errorf("position must be a number, got %q", args[1])
			}
			cfg, err := load()
			if err != nil {
				return err
			}
			// Checked here first too: the app restarts its tailnets on any edit,
			// even one it then refuses.
			if err := cfg.MoveProfile(args[0], pos-1); err != nil {
				return err
			}
			if cfg.FromApp() {
				if _, err := cfg.EditInApp("/profiles/move", tsmux.ProfileEdit{Name: args[0], Index: pos - 1}); err != nil {
					return err
				}
			} else {
				if err := cfg.Normalize(); err != nil {
					return err
				}
				if err := cfg.Save(cfg.Path()); err != nil {
					return err
				}
			}
			emit(map[string]any{"moved": args[0], "position": pos}, func() {
				fmt.Printf("moved %s to position %d\n", args[0], pos)
			})
			return nil
		},
	})

	c.AddCommand(&cobra.Command{
		Use: "logout <name>", Short: "Forget a profile's tailnet credentials", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := load()
			if err != nil {
				return err
			}
			p, ok := cfg.Profiles[args[0]]
			if !ok {
				return fmt.Errorf("no profile %q", args[0])
			}
			var warning string
			st, err := cfg.PostLogout(args[0])
			if err != nil {
				// Only a daemon that is plainly down, or one without this
				// profile, leaves the state dir free for an offline logout.
				if cfg.RefuseIfRunning(args[0]) != nil {
					return err
				}
				// No node to ask: log out from a short-lived one, then clear the
				// state dir so the next start asks for a new login.
				dir := cfg.StateDir(args[0])
				warning, err = tsmux.PurgeState(cmd.Context(), dir, func(ctx context.Context) error {
					return tsmux.LogoutStopped(ctx, p, dir)
				})
				if err != nil {
					return err
				}
				st = tsmux.Status{
					Profile: args[0], Display: p.DisplayName, State: "Stopped",
					HTTPProxy: fmt.Sprintf("127.0.0.1:%d", p.HTTPPort),
					SOCKS5:    fmt.Sprintf("127.0.0.1:%d", p.SOCKSPort),
				}
			}
			if warning != "" {
				st.Err = warning
			}
			emit(st, func() {
				fmt.Printf("logged %s out; it will ask for a new login\n", args[0])
				if warning != "" {
					fmt.Fprintf(os.Stderr, "warning: %s\n", warning)
				}
			})
			return nil
		},
	})
	return c
}

func cmdProfileSet() *cobra.Command {
	var req tsmux.PrefsRequest
	var acceptRoutes, acceptDNS, shieldsUp, exitNodeLAN, connected bool
	var exitNode, hostname string
	var addSuffix, rmSuffix []string
	c := &cobra.Command{
		Use: "set <name>", Short: "Change one profile's Tailscale preferences", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := load()
			if err != nil {
				return err
			}
			if _, ok := cfg.Profiles[args[0]]; !ok {
				return fmt.Errorf("no profile %q", args[0])
			}
			// Config-level changes (device name, claimed domains) are not live
			// prefs: the daemon fixes both when a node starts, so they apply on
			// its next start. The app restarts its nodes to apply them, so they
			// are checked on this copy first and a conflict costs no restart.
			var host *string
			if cmd.Flags().Changed("hostname") {
				host = &hostname
			}
			if err := cfg.SetProfile(args[0], host, addSuffix, rmSuffix); err != nil {
				return err
			}
			p := cfg.Profiles[args[0]]
			if host != nil || len(addSuffix)+len(rmSuffix) > 0 {
				if cfg.FromApp() {
					if _, err := cfg.EditInApp("/profiles/set", tsmux.ProfileEdit{
						Name: args[0], Hostname: host, AddSuffixes: addSuffix, RemoveSuffixes: rmSuffix,
					}); err != nil {
						return err
					}
				} else if err := cfg.Save(cfg.Path()); err != nil {
					return err
				}
				if onlyConfigChanged(cmd) {
					note := "applies when this profile's node next starts"
					if cfg.FromApp() {
						note = "applied; the app restarted its tailnets"
					}
					emit(map[string]any{"profile": args[0], "hostname": p.Hostname,
						"suffixes": p.Suffixes, "note": note},
						func() {
							fmt.Printf("%s: %s · %s (%s)\n",
								args[0], p.Hostname, strings.Join(p.Suffixes, " "), note)
						})
					return nil
				}
			}

			req.Profile = args[0]
			// Only flags the user actually passed are sent; the rest stay put.
			for name, set := range map[string]func(){
				"connected":     func() { req.Connected = &connected },
				"accept-routes": func() { req.AcceptRoutes = &acceptRoutes },
				"accept-dns":    func() { req.AcceptDNS = &acceptDNS },
				"shields-up":    func() { req.ShieldsUp = &shieldsUp },
				"exit-node":     func() { req.ExitNode = &exitNode },
				"exit-node-lan": func() { req.ExitNodeAllowLAN = &exitNodeLAN },
			} {
				if cmd.Flags().Changed(name) {
					set()
				}
			}
			st, err := cfg.PostPrefs(req)
			if err != nil {
				return err
			}
			emit(st, func() { fmt.Printf("%s: %s\n", st.Profile, st.State) })
			return nil
		},
	}
	c.Flags().BoolVar(&connected, "connected", true, "connect or disconnect this tailnet, leaving the others alone")
	c.Flags().BoolVar(&acceptRoutes, "accept-routes", false, "accept subnet routes advertised by the tailnet")
	c.Flags().BoolVar(&acceptDNS, "accept-dns", false, "use the tailnet's DNS settings")
	c.Flags().BoolVar(&shieldsUp, "shields-up", false, "block incoming connections")
	c.Flags().StringVar(&exitNode, "exit-node", "", "stable node ID of an exit node, or \"\" to clear")
	c.Flags().BoolVar(&exitNodeLAN, "exit-node-lan", false, "allow local network access while using an exit node")
	c.Flags().StringVar(&hostname, "hostname", "", "device name this profile registers in the tailnet (applies on next start)")
	c.Flags().StringSliceVar(&addSuffix, "add-suffix", nil, "also route this DNS suffix to this tailnet, e.g. .example.com")
	c.Flags().StringSliceVar(&rmSuffix, "remove-suffix", nil, "stop routing this DNS suffix to this tailnet")
	return c
}

func cmdProfileRouteIP() *cobra.Command {
	return &cobra.Command{
		Use:   "route-ip <name> [<device|service|ip> on|off]",
		Short: "Route a device's or Tailscale Service's IP address to this profile, or list them",
		Long: "IP literals route nowhere by default: every tailnet hands out 100.x addresses on its own,\n" +
			"so one address can be a different machine in each. This turns routing on for one peer or\n" +
			"service (e.g. svc:romm) at a time. With just the profile, lists them.",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) == 1 || len(args) == 3 && (args[2] == "on" || args[2] == "off") {
				return nil
			}
			return errors.New("usage: tsmux profile route-ip <name> [<device|service|ip> on|off]")
		},
		RunE: func(_ *cobra.Command, args []string) error {
			cfg, err := load()
			if err != nil {
				return err
			}
			if len(args) == 3 {
				st, err := cfg.PostRouteIP(tsmux.RouteIPRequest{Profile: args[0], Target: args[1], On: args[2] == "on"})
				if err != nil {
					return err
				}
				emit(st.RoutedIPs, func() {
					fmt.Printf("%s: routing %s %s\n", args[0], args[1], args[2])
				})
				return nil
			}
			all, err := cfg.FetchStatus()
			if err != nil {
				return err
			}
			i := slices.IndexFunc(all, func(s tsmux.Status) bool { return s.Profile == args[0] })
			if i < 0 {
				return fmt.Errorf("profile %q is not running", args[0])
			}
			st := all[i]
			emit(map[string]any{"devices": st.Devices, "services": st.Services, "routed_ips": st.RoutedIPs}, func() {
				w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
				fmt.Fprintln(w, "NAME\tKIND\tADDRESSES\tROUTED")
				row := func(name, kind string, ips []string, routed bool, by string) {
					state := "off"
					switch {
					case routed:
						state = "on"
					case by != "":
						state = "routed to " + by
					}
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", name, kind, strings.Join(ips, " "), state)
				}
				for _, s := range st.Services {
					row(s.Name, "service", s.IPs, s.Routed, s.RoutedBy)
				}
				for _, d := range st.Devices {
					row(d.Name, "device", d.IPs, d.Routed, d.RoutedBy)
				}
				w.Flush()
			})
			return nil
		},
	}
}

// onlyConfigChanged reports whether every flag passed was config-level, in
// which case there is no live pref to push and no daemon needs to be running.
func onlyConfigChanged(cmd *cobra.Command) bool {
	only := true
	cmd.Flags().Visit(func(f *pflag.Flag) {
		switch f.Name {
		case "hostname", "add-suffix", "remove-suffix", "config", "json", "verbose":
		default:
			only = false
		}
	})
	return only
}

// --- pac --------------------------------------------------------------------

func cmdPAC() *cobra.Command {
	c := &cobra.Command{Use: "pac", Short: "Browser proxy auto-config"}
	c.AddCommand(&cobra.Command{
		Use: "print", Short: "Print the PAC JavaScript",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := load()
			if err != nil {
				return err
			}
			fmt.Print(cfg.PAC())
			return nil
		},
	})
	c.AddCommand(&cobra.Command{
		Use: "url", Short: "Print the PAC URL to paste into a browser",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := load()
			if err != nil {
				return err
			}
			fmt.Println(cfg.PACURL())
			return nil
		},
	})
	c.AddCommand(&cobra.Command{
		Use: "apply", Short: "Point the system proxy at the PAC file",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := loadDaemon()
			if err != nil {
				return err
			}
			if err := cfg.ApplySystemProxy(); err != nil {
				return err
			}
			fmt.Printf("system proxy -> %s\n", cfg.PACURL())
			return nil
		},
	})
	c.AddCommand(&cobra.Command{
		Use: "restore", Short: "Restore the system proxy settings tsmux changed",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := load()
			if err != nil {
				return err
			}
			return cfg.RestoreSystemProxy()
		},
	})
	c.AddCommand(&cobra.Command{
		Use: "status", Short: "Show the current system proxy settings",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := load()
			if err != nil {
				return err
			}
			st, err := cfg.SystemProxyStatus()
			if err != nil {
				return err
			}
			emit(st, func() {
				w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
				fmt.Fprintln(w, "SERVICE\tENABLED\tURL")
				for _, s := range st {
					fmt.Fprintf(w, "%s\t%t\t%s\n", s.Service, s.Enabled, s.URL)
				}
				w.Flush()
			})
			return nil
		},
	})
	return c
}

// --- env / run --------------------------------------------------------------

func proxyEnv(cfg *tsmux.Config) []string {
	http := "http://" + cfg.Router.HTTPProxy
	// socks5h keeps name resolution inside the tailnet rather than on the host.
	socks := "socks5h://" + cfg.Router.SOCKS5Proxy
	return []string{
		"HTTP_PROXY=" + http, "http_proxy=" + http,
		"HTTPS_PROXY=" + http, "https_proxy=" + http,
		"ALL_PROXY=" + socks, "all_proxy=" + socks,
		"NO_PROXY=localhost,127.0.0.1,::1", "no_proxy=localhost,127.0.0.1,::1",
		// Node's built-in fetch ignores the proxy vars without it (Node 24+).
		"NODE_USE_ENV_PROXY=1",
	}
}

func cmdEnv() *cobra.Command {
	return &cobra.Command{
		Use: "env", Short: "Print shell exports pointing at the tsmux router",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := load()
			if err != nil {
				return err
			}
			for _, kv := range proxyEnv(cfg) {
				fmt.Printf("export %s\n", kv)
			}
			return nil
		},
	}
}

func cmdRun() *cobra.Command {
	var profile string
	c := &cobra.Command{
		Use: "run <command> [args...]", Short: "Run a command with tsmux proxy env applied",
		Args: cobra.MinimumNArgs(1), DisableFlagsInUseLine: true,
		// Everything after the command name belongs to the wrapped command;
		// without this, `tsmux run curl -sS ...` dies on curl's own flags.
		TraverseChildren: false,
		RunE: func(_ *cobra.Command, args []string) error {
			cfg, err := load()
			if err != nil {
				return err
			}
			if profile != "" {
				p, ok := cfg.Profiles[profile]
				if !ok {
					return fmt.Errorf("no profile %q", profile)
				}
				// Pin the child to one tailnet by aiming it at that profile's ports.
				cfg.Router.HTTPProxy = fmt.Sprintf("127.0.0.1:%d", p.HTTPPort)
				cfg.Router.SOCKS5Proxy = fmt.Sprintf("127.0.0.1:%d", p.SOCKSPort)
			}
			cmd := exec.Command(args[0], args[1:]...)
			cmd.Env = append(os.Environ(), proxyEnv(cfg)...)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
			if err := cmd.Run(); err != nil {
				var ee *exec.ExitError
				if errors.As(err, &ee) {
					os.Exit(ee.ExitCode())
				}
				return err
			}
			return nil
		},
	}
	c.Flags().StringVar(&profile, "profile", "", "pin the command to one profile's proxy")
	c.Flags().SetInterspersed(false)
	return c
}

// --- connect / tunnel / dns / ssh -------------------------------------------

// withManager starts the tailnets, runs fn, and tears everything down. Used by
// the one-shot commands so they work without a running `tsmux up`.
func withManager(ctx context.Context, fn func(context.Context, *tsmux.Manager, *tsmux.Config) error) error {
	cfg, err := load()
	if err != nil {
		return err
	}
	m := tsmux.NewManager(cfg, verbose)
	if err := m.Start(ctx); err != nil {
		return err
	}
	defer m.Close()
	return fn(ctx, m, cfg)
}

func cmdConnect() *cobra.Command {
	return &cobra.Command{
		Use: "connect <host> <port>", Short: "Pipe stdin/stdout to a tailnet host (ssh ProxyCommand)",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := net.JoinHostPort(args[0], args[1])
			// The app's nodes live in its extension, whose state dirs this
			// process can't open; reach them through the owning tailnet's SOCKS port.
			if cfg, err := load(); err == nil && cfg.FromApp() {
				match, err := cfg.Route(target)
				if err != nil {
					return err
				}
				d, err := proxy.SOCKS5("tcp", fmt.Sprintf("127.0.0.1:%d", match.Profile.SOCKSPort), nil, proxy.Direct)
				if err != nil {
					return err
				}
				conn, err := d.Dial("tcp", target)
				if err != nil {
					return err
				}
				defer conn.Close()
				return tsmux.PipeStdio(conn)
			}
			return withManager(cmd.Context(), func(ctx context.Context, m *tsmux.Manager, _ *tsmux.Config) error {
				conn, err := m.Dial(ctx, "tcp", target)
				if err != nil {
					return err
				}
				defer conn.Close()
				return tsmux.PipeStdio(conn)
			})
		},
	}
}

func cmdTunnel() *cobra.Command {
	var listen, profile string
	c := &cobra.Command{
		Use: "tunnel <target-host:port>", Short: "Forward a loopback port into one tailnet",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withManager(cmd.Context(), func(ctx context.Context, m *tsmux.Manager, cfg *tsmux.Config) error {
				dial := m.Dial
				if profile != "" {
					n, err := m.Node(profile)
					if err != nil {
						return err
					}
					dial = n.Dial
				}
				ln, err := net.Listen("tcp", listen)
				if err != nil {
					return err
				}
				defer ln.Close()
				log.Printf("tunnel %s -> %s", listen, args[0])
				go func() { <-ctx.Done(); ln.Close() }()
				err = tsmux.ServeTunnel(ln, args[0], dial)
				if ctx.Err() != nil {
					return nil
				}
				return err
			})
		},
	}
	c.Flags().StringVar(&listen, "listen", "127.0.0.1:0", "loopback listener, e.g. 127.0.0.1:13389")
	c.Flags().StringVar(&profile, "profile", "", "explicit profile (required for raw IP targets)")
	c.MarkFlagRequired("listen")
	return c
}

func cmdDNS() *cobra.Command {
	c := &cobra.Command{Use: "dns", Short: "Profile-scoped DNS"}
	c.AddCommand(&cobra.Command{
		Use: "query <host>", Short: "Resolve a name inside its owning tailnet", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withManager(cmd.Context(), func(ctx context.Context, m *tsmux.Manager, _ *tsmux.Config) error {
				n, match, err := m.Pick(args[0])
				if err != nil {
					return err
				}
				ips, err := n.Resolve(ctx, tsmux.SplitHost(args[0]))
				if err != nil {
					return err
				}
				addrs := make([]string, len(ips))
				for i, ip := range ips {
					addrs[i] = ip.String()
				}
				emit(map[string]any{"host": args[0], "profile": match.Profile.Name, "addrs": addrs}, func() {
					fmt.Printf("%s [%s] -> %s\n", args[0], match.Profile.Name, strings.Join(addrs, " "))
				})
				return nil
			})
		},
	})
	return c
}

func cmdSCP() *cobra.Command {
	return &cobra.Command{
		Use: "scp [scp args...] <source...> <target>", Short: "Copy files to or from tailnet hosts through the owning profile",
		Args: cobra.MinimumNArgs(2), DisableFlagParsing: true,
		RunE: func(_ *cobra.Command, args []string) error { return runSSHTool("scp", args) },
	}
}

func cmdSSH() *cobra.Command {
	c := &cobra.Command{
		Use: "ssh <[user@]host> [ssh args...]", Short: "SSH to a tailnet host through the owning profile",
		Args: cobra.MinimumNArgs(1), DisableFlagsInUseLine: true,
		RunE: func(_ *cobra.Command, args []string) error { return runSSH(args) },
	}
	return c
}

func runSSH(args []string) error { return runSSHTool("ssh", args) }

// remoteHost is the host a command line for ssh or scp talks to: ssh's first
// argument, or scp's first [user@]host:path operand.
func remoteHost(tool string, args []string) string {
	target := ""
	for _, a := range args {
		if tool == "ssh" {
			target = a
			break
		}
		if h, _, ok := strings.Cut(a, ":"); ok && !strings.HasPrefix(a, "-") && !strings.Contains(h, "/") {
			target = h
			break
		}
	}
	if _, host, ok := strings.Cut(target, "@"); ok {
		return host
	}
	return target
}

func runSSHTool(tool string, args []string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	// Run as the ~/.local/bin/tailscale link, `tailscale connect` would be refused.
	// shortcut: a copy renamed to tailscale still breaks, when someone copies instead of linking.
	if real, err := filepath.EvalSymlinks(self); err == nil {
		self = real
	}
	pc := fmt.Sprintf("%s connect %%h %%p", self)
	if cfgPath != "" {
		pc = fmt.Sprintf("%s --config %s connect %%h %%p", self, cfgPath)
	}
	sshArgs := []string{"-o", "ProxyCommand=" + pc}
	var knownHosts string
	// Pin the host key control advertises for a Tailscale SSH host, as
	// `tailscale ssh` does; other hosts keep the user's own known_hosts.
	host := remoteHost(tool, args)
	if cfg, err := load(); err == nil {
		if sts, err := cfg.FetchStatus(); err == nil {
			if lines := tsmux.KnownHosts(sts, host); lines != nil {
				f, err := os.CreateTemp("", "tsmux-known-hosts-*")
				if err != nil {
					return err
				}
				knownHosts = f.Name()
				defer os.Remove(knownHosts)
				if _, err := f.Write(lines); err != nil {
					f.Close()
					return err
				}
				f.Close()
				sshArgs = append(sshArgs,
					"-o", "UserKnownHostsFile="+knownHosts,
					"-o", "StrictHostKeyChecking=yes",
					"-o", "UpdateHostKeys=no")
			}
		}
	}
	sshArgs = append(sshArgs, args...)
	cmd := exec.Command(tool, sshArgs...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		// os.Exit skips defers; the temp known_hosts goes first.
		if knownHosts != "" {
			os.Remove(knownHosts)
		}
		os.Exit(ee.ExitCode())
	}
	return err
}

// --- expiry -----------------------------------------------------------------

func cmdExpiry() *cobra.Command {
	var warnDays int
	var standalone, notify bool
	c := &cobra.Command{
		Use:   "expiry",
		Short: "Report how long each tailnet's node key has left",
		Long: "Report how long each tailnet's node key has left.\n\n" +
			"Exits 1 if any key has expired or is inside the warning window. A node\n" +
			"key cannot be renewed unattended: renewing means signing in again in a\n" +
			"browser, or disabling key expiry for the device in the admin console.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := load()
			if err != nil {
				return err
			}
			st, err := fetchStatus(cmd.Context(), cfg, standalone)
			if err != nil {
				return err
			}
			rs := tsmux.ExpiryReports(st, time.Now(), time.Duration(warnDays)*24*time.Hour)
			summary := tsmux.ExpirySummary(rs)
			emit(rs, func() {
				w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
				fmt.Fprintln(w, "PROFILE\tSTATE\tKEY EXPIRY\tEXPIRES")
				for _, r := range rs {
					when := "—"
					if r.Expires != nil {
						when = r.Expires.Local().Format("2006-01-02 15:04")
					}
					left := string(r.Level)
					if r.DaysLeft != nil && r.Level != tsmux.ExpiryExpired {
						left = fmt.Sprintf("%s (%dd)", r.Level, *r.DaysLeft)
					}
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", r.Profile, r.State, left, when)
				}
				w.Flush()
				if summary != "" {
					fmt.Println(summary)
				}
			})
			if summary != "" {
				if notify {
					notifyUser("Tailscale key expiring", summary)
				}
				os.Exit(1)
			}
			return nil
		},
	}
	c.Flags().IntVar(&warnDays, "warn-days", int(tsmux.DefaultExpiryWarn/(24*time.Hour)), "warn this many days before a key expires")
	c.Flags().BoolVar(&standalone, "standalone", false, "start nodes locally if no daemon is running")
	c.Flags().BoolVar(&notify, "notify", false, "post a macOS notification when a key needs attention")
	return c
}

// notifyUser posts a macOS notification. osascript rather than a framework
// binding: this runs from a LaunchAgent with no bundle to hang a notification
// off. Passing the text as an argv item keeps quoting out of it.
func notifyUser(title, body string) {
	if runtime.GOOS != "darwin" {
		return
	}
	script := `on run argv
	display notification (item 1 of argv) with title "TSMux" subtitle (item 2 of argv)
end run`
	if err := exec.Command("osascript", "-e", script, body, title).Run(); err != nil {
		log.Printf("could not post notification: %v", err)
	}
}

// --- doctor / version -------------------------------------------------------

func cmdDoctor() *cobra.Command {
	return &cobra.Command{
		Use: "doctor", Short: "Check config, ports, and routing overlaps",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := load()
			if err != nil {
				return err
			}
			var problems []string
			claim := map[string]string{}
			for _, p := range cfg.Ordered() {
				for _, s := range p.Suffixes {
					if prev, ok := claim[s]; ok {
						problems = append(problems, fmt.Sprintf("suffix %s claimed by both %s and %s", s, prev, p.Name))
					}
					claim[s] = p.Name
				}
			}
			roots := 0
			for _, p := range cfg.Ordered() {
				if p.MatchRoot {
					roots++
				}
			}
			if roots > 1 {
				problems = append(problems, fmt.Sprintf("%d profiles set match_root; bare hostnames will be ambiguous", roots))
			}
			for _, addr := range append([]string{cfg.Router.HTTPProxy, cfg.Router.SOCKS5Proxy, cfg.Router.PACListen}, portsOf(cfg)...) {
				if ln, err := net.Listen("tcp", addr); err != nil {
					problems = append(problems, fmt.Sprintf("port %s is already in use", addr))
				} else {
					ln.Close()
				}
			}
			if len(cfg.Ordered()) == 0 {
				problems = append(problems, "no profiles configured")
			}
			if live, err := cfg.FetchStatus(); err == nil {
				for _, s := range live {
					if s.SuffixConflict != "" {
						problems = append(problems, fmt.Sprintf("%s learned suffix %s but %s already claims it; %s is reachable only on %s",
							s.Profile, s.MagicDNSSuffix, s.SuffixConflict, s.Profile, s.HTTPProxy))
					}
				}
			}
			emit(map[string]any{"config": cfg.Path(), "problems": problems}, func() {
				fmt.Printf("config: %s\nprofiles: %d\n", cfg.Path(), len(cfg.Ordered()))
				if len(problems) == 0 {
					fmt.Println("no problems found")
					return
				}
				for _, p := range problems {
					fmt.Println("problem: " + p)
				}
			})
			if len(problems) > 0 {
				os.Exit(1)
			}
			return nil
		},
	}
}

func portsOf(cfg *tsmux.Config) []string {
	var out []string
	for _, p := range cfg.Ordered() {
		out = append(out, fmt.Sprintf("127.0.0.1:%d", p.HTTPPort), fmt.Sprintf("127.0.0.1:%d", p.SOCKSPort))
	}
	return out
}

// tailscaleVersion reports the tailscale.com the binary was actually linked
// against. Read from the build info rather than injected by a build flag: a
// flag is a second place to update and can quietly disagree with what was
// compiled in, which is the one thing this string exists to tell you.
func tailscaleVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, dep := range info.Deps {
		if dep.Path == "tailscale.com" {
			return dep.Version
		}
	}
	return ""
}

func cmdVersion() *cobra.Command {
	return &cobra.Command{
		Use: "version", Short: "Print version information",
		Run: func(_ *cobra.Command, _ []string) {
			ts := tailscaleVersion()
			emit(map[string]string{"version": version, "tailscale": ts}, func() {
				if ts == "" {
					fmt.Println(version)
					return
				}
				fmt.Printf("%s (ts %s)\n", version, ts)
			})
		},
	}
}
