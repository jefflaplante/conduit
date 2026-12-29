package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"conduit/internal/config"
	"conduit/internal/members"
	internalssh "conduit/internal/ssh"

	"github.com/spf13/cobra"
)

var (
	sshKeysPath    string
	sshHostKeyPath string
	sshKeyMember   string
)

// memberKeysPath is the file of household members' SSH keys.
func memberKeysPath() (string, error) {
	root, err := memberDataRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(members.Dir(root), internalssh.MemberKeysFile), nil
}

// ownerKeysPath is the owner's authorized_keys as the gateway reads it: the
// flag, the config's ssh.authorized_keys_path, else the data directory's.
func ownerKeysPath() string {
	if sshKeysPath != "" {
		return sshKeysPath
	}
	if cfgFile != "" {
		if cfg, err := config.Load(cfgFile); err == nil && cfg.SSH.AuthorizedKeysPath != "" {
			return cfg.SSH.AuthorizedKeysPath
		}
	}
	if root, err := memberDataRoot(); err == nil {
		return filepath.Join(root, "authorized_keys")
	}
	return internalssh.OwnerKeysPath("")
}

// addMemberSSHKey ties a key to a household member.
func addMemberSSHKey(out io.Writer, name, keyData string) error {
	if reason := agentShellReason(); reason != "" {
		return errors.New(reason)
	}
	id, err := members.IDFromSlug(strings.TrimPrefix(name, "m_"))
	if err != nil {
		return err
	}
	if err := checkActiveMember(id); err != nil {
		return err
	}
	path, err := memberKeysPath()
	if err != nil {
		return err
	}
	fp, err := internalssh.AddMemberKey(path, ownerKeysPath(), id, keyData)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Added %s for %s. With it they sign in as themselves: their own conversations, commands and tools, and no shell.\n", fp, id)
	return nil
}

var sshKeysCmd = &cobra.Command{
	Use:   "ssh-keys",
	Short: "Manage SSH authorized keys",
	Long: `Add, list, and remove SSH public keys for TUI SSH access.

A key signs in as the owner, unless it was added with --principal for a
household member.`,
}

var sshKeysListCmd = &cobra.Command{
	Use:   "list",
	Short: "List authorized SSH public keys",
	RunE: func(cmd *cobra.Command, args []string) error {
		var memberKeys []internalssh.MemberKey
		path, err := memberKeysPath()
		if err == nil {
			memberKeys, err = internalssh.LoadMemberKeys(path)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Warning: household members' keys are not shown:", err)
		}
		entries, err := internalssh.ListAuthorizedKeys(sshKeysPath)
		if err != nil && (len(memberKeys) == 0 || !errors.Is(err, os.ErrNotExist)) {
			return fmt.Errorf("failed to list keys: %w", err)
		}

		if len(entries)+len(memberKeys) == 0 {
			fmt.Println("No authorized keys found.")
			fmt.Println("Add one with: conduit ssh-keys add <key-file-or-string>")
			return nil
		}

		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "FINGERPRINT\tPRINCIPAL\tCOMMENT")
		fmt.Fprintln(w, "-----------\t---------\t-------")
		row := func(who string, entry internalssh.KeyEntry) {
			comment := entry.Comment
			if comment == "" {
				comment = "(no comment)"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\n", entry.Fingerprint, who, comment)
		}
		for _, entry := range entries {
			row("owner", entry)
		}
		for _, k := range memberKeys {
			row(k.Principal, k.KeyEntry)
		}
		w.Flush()
		return nil
	},
}

var sshKeysAddCmd = &cobra.Command{
	Use:   "add <key-file-or-string>",
	Short: "Add an SSH public key",
	Long: `Add an SSH public key to the authorized keys list.
The argument can be a path to a public key file (e.g., ~/.ssh/id_ed25519.pub)
or the key string itself.

Without --principal the key is the owner's: whoever holds it has everything
you have here. With --principal m_<name> it is that household member's.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		keyData := args[0]

		// Check if it's a file path
		if _, err := os.Stat(keyData); err == nil {
			data, err := os.ReadFile(keyData)
			if err != nil {
				return fmt.Errorf("failed to read key file: %w", err)
			}
			keyData = strings.TrimSpace(string(data))
		}

		if sshKeyMember != "" {
			return addMemberSSHKey(cmd.OutOrStdout(), sshKeyMember, keyData)
		}
		if path, err := memberKeysPath(); err == nil {
			if who, err := internalssh.MemberOfKey(path, keyData); err != nil {
				return err
			} else if who != "" {
				return fmt.Errorf("that key is %s's; remove it first if it is to be the owner's", who)
			}
		}
		if err := internalssh.AddAuthorizedKey(sshKeysPath, keyData); err != nil {
			return err
		}

		fmt.Println("SSH public key added successfully.")
		return nil
	},
}

var sshKeysRemoveCmd = &cobra.Command{
	Use:   "remove <fingerprint>",
	Short: "Remove an SSH public key by fingerprint",
	Long: `Remove an SSH public key from the authorized keys list.
Use 'conduit ssh-keys list' to find the fingerprint.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if path, err := memberKeysPath(); err == nil {
			n, err := internalssh.RemoveMemberKeys(path, func(k internalssh.MemberKey) bool { return k.Fingerprint == args[0] })
			if err != nil {
				return err
			}
			if n > 0 {
				fmt.Println("SSH public key removed successfully. A session open with it ends within a second or two.")
				return nil
			}
		}
		if err := internalssh.RemoveAuthorizedKey(sshKeysPath, args[0]); err != nil {
			return err
		}
		fmt.Println("SSH public key removed successfully.")
		return nil
	},
}

var sshKeysInitCmd = &cobra.Command{
	Use:   "init",
	Short: "Initialize SSH key infrastructure",
	Long:  "Create the host key directory and empty authorized_keys file.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return internalssh.InitSSHKeys(sshHostKeyPath, sshKeysPath)
	},
}

func init() {
	sshKeysCmd.PersistentFlags().StringVar(&sshKeysPath, "authorized-keys", "", "Path to authorized_keys file (default: ~/.conduit/authorized_keys)")
	sshKeysInitCmd.Flags().StringVar(&sshHostKeyPath, "host-key", "", "Path to SSH host key (default: ~/.conduit/ssh_host_key)")

	sshKeysAddCmd.Flags().StringVar(&sshKeyMember, "principal", "", "The household member (m_<name>) the key signs in as; without it the key is the owner's")
	sshKeysCmd.AddCommand(sshKeysListCmd)
	sshKeysCmd.AddCommand(sshKeysAddCmd)
	sshKeysCmd.AddCommand(sshKeysRemoveCmd)
	sshKeysCmd.AddCommand(sshKeysInitCmd)
}
