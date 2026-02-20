package dynaward

import (
	"time"

	"github.com/spf13/cobra"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
	"k8s.io/kubectl/pkg/util/i18n"
)

func NewCommand(f cmdutil.Factory, s genericiooptions.IOStreams) *cobra.Command {
	o := &Options{
		IOStreams:       s,
		Listen:         "localhost:3128",
		Verbosity:      InfoVerbosityLevel,
		ConnectTimeout:        10 * time.Second,
		RequestTimeout:        120 * time.Second,
		IdleTimeout:           5 * time.Minute,
		ConnectionTTL:         30 * time.Minute,
		ConnectionsPerService: 2,
	}

	cmd := &cobra.Command{
		Use:                   "kubectl-dynaward [ -A ]",
		DisableFlagsInUseLine: true,
		Short:                 i18n.T("Dynamically port-forward into the cluster"),
		Run: func(cmd *cobra.Command, args []string) {
			cmdutil.CheckErr(o.Complete(f, cmd, args))
			cmdutil.CheckErr(o.Validate(cmd))
			cmdutil.CheckErr(o.Run(f))
		},
		SuggestFor: []string{"sh"},
	}

	o.Bind(cmd)
	return cmd
}
