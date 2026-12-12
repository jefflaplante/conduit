package main

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"conduit/internal/config"
)

// configPathValue is one path the config names and the key that names it.
type configPathValue struct {
	Key  string
	Path string
}

// configPathValues walks the parsed config and returns the value of every
// key that holds a file system path: fields tagged cfg:"path", and keys
// named like one (path, *_path, *_dir, *_file, *_paths). It reads no key by
// name, so a path key added to the config later is picked up without a
// change here. Relative values are resolved against the config's directory;
// URLs and unexpanded ${VAR} values are skipped.
func configPathValues(cfg *config.Config, configPath string) []configPathValue {
	dir, err := filepath.Abs(filepath.Dir(configPath))
	if err != nil {
		dir = filepath.Dir(configPath)
	}
	home, _ := os.UserHomeDir()
	var out []configPathValue
	add := func(key, v string) {
		if v == "" || strings.Contains(v, "://") || strings.Contains(v, "${") || strings.ContainsAny(v, "\n\x00") {
			return
		}
		switch {
		case v == "~" || strings.HasPrefix(v, "~/"):
			if home == "" {
				return
			}
			v = filepath.Join(home, strings.TrimPrefix(v, "~"))
		case !filepath.IsAbs(v):
			v = filepath.Join(dir, v)
		}
		out = append(out, configPathValue{Key: key, Path: filepath.Clean(v)})
	}
	var walk func(v reflect.Value, key string, depth int)
	walk = func(v reflect.Value, key string, depth int) {
		if depth > 12 {
			return
		}
		switch v.Kind() {
		case reflect.Pointer, reflect.Interface:
			if !v.IsNil() {
				walk(v.Elem(), key, depth+1)
			}
		case reflect.Struct:
			t := v.Type()
			for i := 0; i < t.NumField(); i++ {
				f := t.Field(i)
				if !f.IsExported() {
					continue
				}
				name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
				if name == "-" {
					continue
				}
				child := key
				if name != "" {
					child = strings.TrimPrefix(key+"."+name, ".")
				}
				fv := v.Field(i)
				if isPathKey(name, f.Tag.Get("cfg")) {
					switch fv.Kind() {
					case reflect.String:
						add(child, fv.String())
						continue
					case reflect.Slice:
						if fv.Type().Elem().Kind() == reflect.String {
							for j := 0; j < fv.Len(); j++ {
								add(child, fv.Index(j).String())
							}
							continue
						}
					}
				}
				walk(fv, child, depth+1)
			}
		case reflect.Slice, reflect.Array:
			for i := 0; i < v.Len(); i++ {
				walk(v.Index(i), key+"[]", depth+1)
			}
		case reflect.Map:
			if v.Type().Key().Kind() != reflect.String {
				return
			}
			iter := v.MapRange()
			for iter.Next() {
				walk(iter.Value(), key+".*", depth+1)
			}
		}
	}
	walk(reflect.ValueOf(cfg), "", 0)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// isPathKey reports whether a config key holds a path, by its cfg tag or
// its name.
func isPathKey(jsonName, cfgTag string) bool {
	for _, opt := range strings.Split(cfgTag, ",") {
		if opt == "path" {
			return true
		}
	}
	switch {
	case jsonName == "path", jsonName == "dir", jsonName == "file":
		return true
	}
	for _, sfx := range []string{"_path", "_dir", "_file", "_paths"} {
		if strings.HasSuffix(jsonName, sfx) {
			return true
		}
	}
	return false
}
