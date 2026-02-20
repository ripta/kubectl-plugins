package dynaward

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/thediveo/enumflag/v2"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
)

type Options struct {
	genericiooptions.IOStreams

	Listen string

	Control   bool
	Verbosity VerbosityLevel

	ConnectTimeout        time.Duration
	RequestTimeout        time.Duration
	IdleTimeout           time.Duration
	ConnectionTTL         time.Duration
	ConnectionsPerService int

	Namespaces        []string
	AllNamespaces     bool
	ExplicitNamespace bool
}

func (o *Options) Bind(cmd *cobra.Command) {
	cmd.PersistentFlags().BoolVarP(&o.Control, "control", "c", o.Control, "Enable control endpoint")
	cmd.PersistentFlags().StringVarP(&o.Listen, "listen", "L", o.Listen, "Listen IP:port")

	cmd.PersistentFlags().BoolVarP(&o.AllNamespaces, "all-namespaces", "A", o.AllNamespaces, "Allow forwarding to all namespaces")

	cmd.PersistentFlags().DurationVar(&o.ConnectTimeout, "connect-timeout", o.ConnectTimeout, "Timeout for establishing new connections")
	cmd.PersistentFlags().DurationVar(&o.RequestTimeout, "request-timeout", o.RequestTimeout, "Timeout for individual proxy requests")
	cmd.PersistentFlags().DurationVar(&o.IdleTimeout, "idle-timeout", o.IdleTimeout, "Evict connections idle longer than this duration")
	cmd.PersistentFlags().DurationVar(&o.ConnectionTTL, "connection-ttl", o.ConnectionTTL, "Maximum lifetime of a connection")
	cmd.PersistentFlags().IntVar(&o.ConnectionsPerService, "connections-per-service", o.ConnectionsPerService, "Number of connections per service (each to a different pod)")

	vl := enumflag.New(&o.Verbosity, "verbosity", VerbosityLevelOptions, enumflag.EnumCaseSensitive)
	cmd.PersistentFlags().VarP(vl, "log-level", "l", "Log verbosity level, one of: info, debug, trace (default: info)")
}

// Complete takes the command arguments and factory and infers any remaining options.
func (o *Options) Complete(f cmdutil.Factory, cmd *cobra.Command, args []string) error {
	kcl := f.ToRawKubeConfigLoader()

	ns, explicit, err := kcl.Namespace()
	if err != nil {
		return err
	}

	if ns != "" {
		o.Namespaces = []string{ns}
		o.ExplicitNamespace = explicit
	}

	// TODO(ripta): exclude kube-system?
	if o.AllNamespaces {
		o.ExplicitNamespace = false
	}

	return nil
}

// Validate checks the set of flags provided by the user.
func (o *Options) Validate(_ *cobra.Command) error {
	if len(o.Namespaces) > 0 && o.AllNamespaces {
		return fmt.Errorf("only one of --namespace or --all-namespaces may be set")
	}

	if !strings.Contains(o.Listen, ":") {
		return fmt.Errorf("expecting listen %q to contain ':' in the form of IP:PORT", o.Listen)
	}

	if o.ConnectionsPerService < 1 {
		return fmt.Errorf("--connections-per-service must be at least 1, got %d", o.ConnectionsPerService)
	}

	return nil
}
