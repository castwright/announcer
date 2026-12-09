//go:build nocastwright

package main

import (
	"context"
	"errors"
)

const castwrightBuilt = false

func cmdPlugin(context.Context, *Env, []string) error {
	return errors.New("this announcer was built without Castwright mode (the nocastwright tag)")
}
