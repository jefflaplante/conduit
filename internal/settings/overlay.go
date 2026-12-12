package settings

import (
	"fmt"
	"reflect"

	"conduit/internal/config"
)

// Skip is a row an overlay left out, and why.
type Skip struct {
	Row    Row
	Reason string
}

// Result is a config file with the settings rows laid over it.
type Result struct {
	// Data is the merged document; Config is it parsed and validated like
	// a config file at startup.
	Data   []byte
	Config *config.Config
	// Applied are the rows in effect, Skipped those left out.
	Applied []Row
	Skipped []Skip
	// Shadowed are applied rows whose key the config file also sets, to a
	// different value: the file's value has no effect.
	Shadowed []Row
}

// Overlay lays rows (in List order) over the config file. A row is skipped
// when its seal is bad, its key is no longer a runtime key, it names
// something the file no longer has (a removed provider), or the config
// would not validate with it. The file alone must be valid.
func Overlay(file []byte, rows []Row) (*Result, error) {
	res := &Result{}
	fileDoc, err := config.ParseDocument(file)
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	data := file
	cfg, err := config.Parse(file)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if !r.Valid {
			res.Skipped = append(res.Skipped, Skip{r, "seal does not match (not written by this gateway's secret)"})
			continue
		}
		if _, ok := Classify(r.Path); !ok {
			res.Skipped = append(res.Skipped, Skip{r, "not a runtime key"})
			continue
		}
		doc, err := config.ParseDocument(data)
		if err != nil {
			return nil, fmt.Errorf("parse config: %w", err)
		}
		_, changed, err := doc.Set(r.Path, r.Value, r.Deleted)
		if err != nil {
			res.Skipped = append(res.Skipped, Skip{r, err.Error()})
			continue
		}
		if changed {
			next := doc.Bytes()
			c, err := config.Parse(next)
			if err != nil {
				res.Skipped = append(res.Skipped, Skip{r, "config invalid with it: " + err.Error()})
				continue
			}
			data, cfg = next, c
		}
		res.Applied = append(res.Applied, r)
		if v, _, found, err := fileDoc.Lookup(r.Path); err == nil && found {
			if r.Deleted || !reflect.DeepEqual(v, r.Value) {
				res.Shadowed = append(res.Shadowed, r)
			}
		}
	}
	res.Data, res.Config = data, cfg
	return res, nil
}
