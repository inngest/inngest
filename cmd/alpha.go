package main

import (
	"github.com/inngest/inngest/cmd/apiv2cli"
	"github.com/inngest/inngest/cmd/conformance"
	"github.com/inngest/inngest/cmd/constraintstore"
	"github.com/inngest/inngest/cmd/debug"
	"github.com/inngest/inngest/cmd/doctor"
	"github.com/inngest/inngest/cmd/statestore"
	"github.com/urfave/cli/v3"
)

func alpha() *cli.Command {
	return &cli.Command{
		Name:   "alpha",
		Hidden: true,
		Usage:  "experimental CLI commands",
		Commands: []*cli.Command{
			apiv2cli.MovedCommand(),
			conformance.Command(),
			constraintstore.Command(),
			debug.Command(),
			doctor.Command(),
			statestore.Command(),
		},
	}
}
