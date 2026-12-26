package main

import (
	"encoding/json"
	"errors"
	"flag"
	"log"
	"os"

	"github.com/goforj/wire/internal/wire"
)

// diagnosticOutput reserves stdout for machine-readable diagnostics when requested.
type diagnosticOutput struct {
	json bool
}

// addFlags gives check and gen the same diagnostic contract.
func (d *diagnosticOutput) addFlags(f *flag.FlagSet) {
	f.BoolVar(&d.json, "json", false, "write one JSON diagnostic per error to stdout")
}

// failure keeps setup and write errors on the original log path in text mode.
func (d diagnosticOutput) failure(err error) {
	if d.json {
		d.report([]error{err})
		return
	}
	log.Println(err)
}

// report preserves the normal exit status and keeps progress messages on stderr.
func (d diagnosticOutput) report(errs []error) {
	if !d.json {
		logErrors(errs)
		return
	}
	encoder := json.NewEncoder(os.Stdout)
	for _, err := range errs {
		record := struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			*wire.MissingProviderError
		}{Code: "error", Message: err.Error()}
		if errors.As(err, &record.MissingProviderError) {
			record.Code = "missing-provider"
		}
		if err := encoder.Encode(record); err != nil {
			log.Printf("write diagnostic: %v", err)
			return
		}
	}
}
