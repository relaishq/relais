// relais-packettrace collects a single rehearsal interface or analyzes a
// combined trace offline. Closing collect's stdin drains and finalizes it.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"

	"github.com/relaishq/relais/internal/packettrace"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "packet-trace-command-failed")
		os.Exit(1)
	}
}
func run(args []string, stop io.Reader, out io.Writer) error {
	if len(args) == 2 && args[0] == "analyze" {
		f, err := os.Open(args[1])
		if err != nil {
			return err
		}
		defer f.Close()
		a, err := packettrace.Read(f)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(packettrace.Analyze(a))
	}
	if len(args) == 0 || args[0] != "collect" {
		return errors.New("expected analyze or collect")
	}
	flags := flag.NewFlagSet("collect", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var c packettrace.CaptureConfig
	source := flags.Uint("source", 0, "numeric interface source alias")
	flags.StringVar(&c.Interface, "interface", "", "service interface")
	flags.IntVar(&c.NamespacePID, "netns-pid", 0, "optional service namespace PID")
	flags.TextVar(&c.LocalIP, "local", netip.Addr{}, "local service IPv4")
	flags.TextVar(&c.CallerIP, "caller", netip.Addr{}, "caller IPv4")
	flags.TextVar(&c.Relays[0], "relay-one", netip.Addr{}, "first relay IPv4")
	flags.TextVar(&c.Relays[1], "relay-two", netip.Addr{}, "second relay IPv4")
	path := flags.String("output", "", "new private spool file")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 || *source < uint(packettrace.Caller) || *source >= 32 || *path == "" {
		return errors.New("invalid collector arguments")
	}
	c.Source = packettrace.Source(*source)
	f, err := os.OpenFile(*path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	j := packettrace.NewJournal()
	collector, err := packettrace.Start(j, c)
	if err != nil {
		return errors.Join(err, j.Archive().Write(f))
	}
	_, ready := fmt.Fprintln(out, "ready")
	if ready == nil {
		_, err = io.Copy(io.Discard, stop)
	}
	collector.Close()
	return errors.Join(ready, err, j.Archive().Write(f))
}
