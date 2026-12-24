package ipquery

import (
	"fmt"
	"net"
	"sort"
	"strings"

	"ipdb/modules/ipipmod"
)

type ipdbReader struct {
	path string
	db   *ipipmod.City
}

func openIPDB(path string) (Reader, error) {
	db, err := ipipmod.NewCityFile(path)
	if err != nil {
		return nil, err
	}
	return &ipdbReader{path: path, db: db}, nil
}

func (r *ipdbReader) Format() Format {
	return FormatIPDB
}

func (r *ipdbReader) Metadata() Metadata {
	langs := r.db.Languages()
	sort.Strings(langs)
	bt := r.db.BuildTime()
	return Metadata{
		Path:      r.path,
		Format:    FormatIPDB,
		BuildTime: &bt,
		IPv4:      r.db.IsIPv4(),
		IPv6:      r.db.IsIPv6(),
		NodeCount: r.db.NodeCount(),
		Languages: langs,
		Fields:    r.db.Fields(),
	}
}

func (r *ipdbReader) ResolveLang(requested string, explicit bool) (string, error) {
	langs := r.db.Languages()
	sort.Strings(langs)
	for _, l := range langs {
		if l == requested {
			return requested, nil
		}
	}
	if !explicit && len(langs) > 0 {
		return langs[0], nil
	}
	return "", fmt.Errorf("language %q not supported (available: %s)", requested, strings.Join(langs, ", "))
}

func (r *ipdbReader) Lookup(ip net.IP, opts QueryOptions) (*Record, error) {
	if ip == nil {
		return nil, ErrInvalidIPAddress
	}
	vals, err := r.db.Find(ip.String(), opts.Lang)
	if err != nil {
		return nil, err
	}

	fieldNames := r.db.Fields()
	fields := make([]Field, 0, len(fieldNames))
	for i, name := range fieldNames {
		val := ""
		if i < len(vals) {
			val = vals[i]
		}
		if !opts.ShowAll && val == "" {
			continue
		}
		fields = append(fields, Field{Name: name, Value: val})
	}
	return &Record{Fields: fields}, nil
}

func (r *ipdbReader) Close() error {
	if r.db != nil {
		return r.db.Close()
	}
	return nil
}
