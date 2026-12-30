package main

import (
	"github.com/spf13/cobra"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/productionstore"
	"io"
	"os"
)

func newMailboxArchiveCommand() *cobra.Command {
	return &cobra.Command{
		Example: `  docbank email mailbox register acme-mail 'Synthetic Acme mail archive'`,
		Long: `No output on success. Keep the archive ID you supplied; mailbox transfer
--archive needs it.`,
		Use:   "register <archive-id> <description>",
		Short: "Register an application-independent EML archive identity",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := daemonconn.Ensure(cmd.Context())
			if err != nil {
				return err
			}
			return c.RegisterMailboxArchive(cmd.Context(), productionstore.MailboxArchive{ID: args[0], Description: args[1]})
		}}
}

func newMailboxTransferCommand() *cobra.Command {
	var archive, reference, dest, settings string
	var revision int64
	command := &cobra.Command{
		Example: `  docbank email mailbox transfer ./message.eml --archive acme-mail --reference message-1 --dest /cases/acme`,
		Long: `Requires: --archive from mailbox register and a stable --reference for this
message. Output: JSON durable transfer receipt.`,
		Use:   "transfer <message.eml>",
		Short: "Transfer one explicitly identified EML with a durable retry receipt",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if archive == "" || reference == "" {
				return productionstore.ErrMailboxInvalid
			}
			c, err := daemonconn.Ensure(cmd.Context())
			if err != nil {
				return err
			}
			dir, err := c.API().ResolvePath(cmd.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: dest}})
			if err != nil {
				return err
			}
			source, err := os.Open(args[0])
			if err != nil {
				return err
			}
			defer func() { _ = source.Close() }()
			info, err := source.Stat()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() || info.Size() > 128<<20 {
				return productionstore.ErrMailboxLimit
			}
			hash, err := daemonconn.HashMailboxSource(cmd.Context(), source, info.Size())
			if err != nil {
				return err
			}
			if _, err = source.Seek(0, io.SeekStart); err != nil {
				return err
			}
			request := productionstore.MailboxTransferRequest{ArchiveID: archive, Reference: reference, DestinationID: dir.ID, Name: "message.eml", Settings: settings, SHA256: hash, Size: info.Size()}
			if cmd.Flags().Changed("if-rev") {
				if revision < 1 {
					return productionstore.ErrMailboxInvalid
				}
				request.ExpectedRevision = &revision
			}
			receipt, err := c.TransferMailboxEML(cmd.Context(), request, source)
			if err != nil {
				return err
			}
			return writeCLIJSON(cmd.OutOrStdout(), receipt)
		}}
	command.Flags().StringVar(&archive, "archive", "", "registered source archive identity")
	command.Flags().StringVar(&reference, "reference", "", "stable occurrence reference within the archive")
	command.Flags().StringVar(&dest, "dest", "/", "destination virtual directory")
	command.Flags().StringVar(&settings, "settings", "docbank-eml-transfer/v1", "stable caller settings identity")
	command.Flags().Int64Var(&revision, "if-rev", 0, "expected target revision when source bytes change")
	return command
}
