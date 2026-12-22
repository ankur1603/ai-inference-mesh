package main

import (
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"time"

	"ai-inference-mesh/internal/cluster"
)

func runWireGuardInvite(args []string) error {
	flags := flag.NewFlagSet("mesh cluster wireguard-invite", flag.ContinueOnError)
	author := flags.String("author", "", "owner cluster state directory")
	source := flags.String("invite", "", "existing signed WireGuard invite")
	ticket := flags.String("ticket", "", "authority-issued WireGuard bootstrap ticket")
	out := flags.String("out", "", "new single-device invite output path")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *author == "" || *source == "" || *ticket == "" || *out == "" {
		return errors.New("provide -author, -invite, -ticket and -out")
	}
	desc, err := cluster.ReadDescriptor(*author)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(*source)
	if err != nil {
		return err
	}
	now := time.Now()
	invite, _, err := cluster.ParseInvite(data, desc.Body.ID, now)
	if err != nil {
		return err
	}
	f, err := os.Open(*ticket)
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return err
	}
	if len(raw) == 0 || len(raw) > 4096 {
		return errors.New("expected a nonempty WireGuard ticket up to 4 KiB")
	}
	invite, err = invite.WithWireGuardBootstrap(*author, desc, raw, now)
	if err != nil {
		return err
	}
	data, err = json.MarshalIndent(invite, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.OpenFile(*out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		_ = os.Remove(*out)
		return err
	}
	return nil
}
