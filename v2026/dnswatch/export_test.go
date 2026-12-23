package dnswatch

import (
	"bufio"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// One record line of a Cloudflare zone export.
type exportRecord struct {
	name       string
	recordType string
	data       string
	proxied    bool
}

// The records of a Cloudflare zone export (GET /zones/{id}/dns_records/export):
// BIND lines, each record's proxy status in its `cf_tags=cf-proxied:` comment.
func readExport(t *testing.T, path string) []exportRecord {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	records := []exportRecord{}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, ";") || strings.TrimSpace(line) == "" {
			continue
		}
		proxied := strings.Contains(line, "cf-proxied:true")
		line = withoutExportComment(line)
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		data := strings.Join(fields[4:], " ")
		if fields[3] == "CAA" && 7 <= len(fields) {
			// "flags tag value", the value unquoted as the resolver reads it
			value := strings.Join(fields[6:], " ")
			if 2 <= len(value) && strings.HasPrefix(value, `"`) && strings.HasSuffix(value, `"`) {
				value = value[1 : len(value)-1]
			}
			data = fields[4] + " " + fields[5] + " " + value
		}
		records = append(records, exportRecord{
			name:       normalizeName(fields[0]),
			recordType: fields[3],
			data:       data,
			proxied:    proxied,
		})
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return records
}

// A line of an export without its comment, which starts at the first ";"
// after a blank outside the data's quotes: a CAA or TXT value may hold "; ".
func withoutExportComment(line string) string {
	quoted := false
	for index, char := range line {
		switch {
		case char == '"':
			quoted = !quoted
		case char == ';' && !quoted && 0 < index && (line[index-1] == ' ' || line[index-1] == '\t'):
			return line[:index-1]
		}
	}
	return line
}

// Export lines read as the resolver reads their records: the comment cut
// outside quotes, and a CAA value unquoted, a "; " inside it kept.
func TestReadExport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "example.com.bind")
	lines := []string{
		";; header",
		"example.com.\t1\tIN\tCAA\t0 issue \"letsencrypt.org\"",
		"example.com.\t1\tIN\tCAA\t0 issuewild \"pki.goog; cansignhttpexchanges=yes\" ; a comment",
		"example.com.\t1\tIN\tMX\t10 mx.example.com.",
		"www.example.com.\t1\tIN\tCNAME\torigin.example.com. ; cf_tags=cf-proxied:true",
		"",
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	got := readExport(t, path)
	want := []exportRecord{
		{name: "example.com", recordType: "CAA", data: "0 issue letsencrypt.org"},
		{name: "example.com", recordType: "CAA", data: "0 issuewild pki.goog; cansignhttpexchanges=yes"},
		{name: "example.com", recordType: "MX", data: "10 mx.example.com."},
		{name: "www.example.com", recordType: "CNAME", data: "origin.example.com.", proxied: true},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("read %+v, want %+v", got, want)
	}
}

// DefaultDomains agrees with a Cloudflare export: every zone exported is
// watched, and for each watched zone its apex NS, MX and CAA are the export's
// (the zone's own CAA: the records Cloudflare adds for Universal SSL are not
// in the export), and each key name's rule is what its records mean once
// Cloudflare serves them. A proxied record answers Cloudflare's addresses and
// an HTTPS record; a DNS-only CNAME answers itself, except at the apex, where
// Cloudflare flattens it into its target's addresses (main-lb.bringyour.com's
// are the lb's); DNS-only addresses answer exactly; no record answers nothing.
// The SES DKIM CNAMEs of a watched zone are exactly the export's CNAMEs to
// dkim.amazonses.com, so a token added at SES and published goes watched too.
// Name the export directory (xops dns/cloudflare-export/<date>) in
// URNETWORK_CLOUDFLARE_EXPORT; without it the test skips, since the export is
// kept in a private repository.
func TestDefaultDomainsMatchCloudflareExport(t *testing.T) {
	directory := os.Getenv("URNETWORK_CLOUDFLARE_EXPORT")
	if directory == "" {
		t.Skip("set URNETWORK_CLOUDFLARE_EXPORT to an export directory, xops dns/cloudflare-export/<date>")
	}
	paths, err := filepath.Glob(filepath.Join(directory, "*.bind"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no zone files in %s (%v)", directory, err)
	}
	domains := map[string]*Domain{}
	for _, domain := range DefaultDomains() {
		domains[domain.Name] = domain
	}
	exported := map[string]bool{}
	for _, path := range paths {
		zone := strings.TrimSuffix(filepath.Base(path), ".bind")
		exported[zone] = true
		domain, ok := domains[zone]
		if !ok {
			t.Errorf("zone %s is exported but not watched", zone)
			continue
		}
		records := readExport(t, path)
		apex := domain.Fqdn("")
		apexData := func(recordType RecordType) []string {
			data := []string{}
			for _, record := range records {
				if record.name == apex && record.recordType == string(recordType) {
					data = append(data, record.data)
				}
			}
			return normalizeValues(recordType, data)
		}
		for recordType, expected := range map[RecordType][]string{TypeNs: domain.Ns, TypeMx: domain.Mx, TypeCaa: domain.Caa} {
			if detail, ok := judgeExactSet(apexData(recordType), normalizeValues(recordType, expected)); !ok {
				t.Errorf("%s %s: the export %s", apex, recordType, detail)
			}
		}
		exportedDkim := []string{}
		for _, record := range records {
			if record.recordType == "CNAME" && strings.HasSuffix(normalizeName(record.data), ".dkim.amazonses.com") {
				exportedDkim = append(exportedDkim, record.name+" "+normalizeName(record.data))
			}
		}
		watchedDkim := []string{}
		for _, token := range domain.SesDkimTokens {
			watchedDkim = append(watchedDkim, domain.Fqdn(token+"._domainkey")+" "+normalizeName(token+".dkim.amazonses.com"))
		}
		if detail, ok := judgeExactSet(exportedDkim, watchedDkim); !ok {
			t.Errorf("%s SES DKIM CNAMEs: the export %s", apex, detail)
		}
		for _, name := range domain.Names {
			fqdn := domain.Fqdn(name.Label)
			var cname string
			addresses := []string{}
			proxied := false
			for _, record := range records {
				if record.name != fqdn {
					continue
				}
				switch record.recordType {
				case "CNAME":
					cname = normalizeName(record.data)
				case "A", "AAAA":
					addresses = append(addresses, record.data)
				default:
					continue
				}
				proxied = proxied || record.proxied
			}
			want := &Name{Label: name.Label}
			switch {
			case proxied:
				want.Addresses = AddressCloudflare
				want.Https = true
			case cname != "" && fqdn == apex && cname == "main-lb.bringyour.com":
				want.Addresses = AddressLb
			case cname != "" && fqdn == apex:
				want.Addresses = AddressFollow
			case cname != "":
				want.Cname = cname
				want.Addresses = AddressFollow
			case 0 < len(addresses):
				want.Addresses = AddressExact
				want.ExactAddresses = addresses
			default:
				want.Addresses = AddressNone
			}
			if name.Cname != want.Cname || name.Addresses != want.Addresses || name.Https != want.Https ||
				!slices.Equal(sortedUnique(name.ExactAddresses), sortedUnique(want.ExactAddresses)) {
				t.Errorf("%s: watched as %+v, the export means %+v", fqdn, *name, *want)
			}
		}
	}
	for _, domain := range DefaultDomains() {
		if slices.ContainsFunc(domain.Ns, func(ns string) bool { return strings.HasSuffix(ns, ".ns.cloudflare.com") }) && !exported[domain.Name] {
			t.Errorf("%s is a Cloudflare zone missing from the export", domain.Name)
		}
	}
}
