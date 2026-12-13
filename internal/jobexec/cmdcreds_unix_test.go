//go:build unix

package jobexec

import (
	"slices"
	"strings"
	"testing"
)

// The values in these tests are made up, and none is a real credential.
const (
	fakeBrokerUser = "fakebrokeruser"
	fakeBrokerPass = "fakebrokerpass"
	fakeCFUser     = "fakecfadmin"
	fakeCFPass     = "fakecfpass"
)

func TestCommandCredentialsWithheld(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, in, want string }{
		{
			"create-service-broker",
			"cf create-service-broker autoscaler fakebrokeruser fakebrokerpass https://broker.example.test",
			"cf create-service-broker autoscaler [withheld] [withheld] https://broker.example.test",
		},
		{
			"update-service-broker",
			"cf update-service-broker autoscaler fakebrokeruser fakebrokerpass https://broker.example.test",
			"cf update-service-broker autoscaler [withheld] [withheld] https://broker.example.test",
		},
		{
			"echoed in an addon's progress line",
			"  - running cf create-service-broker autoscaler fakebrokeruser fakebrokerpass https://broker.example.test",
			"  - running cf create-service-broker autoscaler [withheld] [withheld] https://broker.example.test",
		},
		{
			"colored",
			"[[  - >>running \x1b[32mcf create-service-broker autoscaler fakebrokeruser fakebrokerpass https://broker.example.test\x1b[0m",
			"[[  - >>running cf create-service-broker autoscaler [withheld] [withheld] https://broker.example.test",
		},
		{
			"quoted",
			`cf create-service-broker "autoscaler" 'fakebrokeruser' "fake broker pass" "https://broker.example.test"`,
			`cf create-service-broker "autoscaler" [withheld] [withheld] "https://broker.example.test"`,
		},
		{
			"quote with an escape",
			`cf update-service-broker sb fakebrokeruser "fake\"pass" https://broker.example.test --space-scoped`,
			`cf update-service-broker sb [withheld] [withheld] https://broker.example.test --space-scoped`,
		},
		{
			"password from the environment",
			"cf create-service-broker --update-if-exists scheduler fakebrokeruser https://broker.example.test",
			"cf create-service-broker --update-if-exists scheduler [withheld] https://broker.example.test",
		},
		{
			"a URL that carries a user",
			"cf create-service-broker sb fakebrokeruser fakebrokerpass https://fakebrokeruser:fakebrokerpass@broker.example.test",
			"cf create-service-broker sb [withheld] [withheld] [withheld]",
		},
		{
			"placeholders and shell parameters",
			`cf create-service-broker sb <user> <password> https://broker.example.test; cf update-service-broker "$1" "$2" "$3" "$4"`,
			`cf create-service-broker sb <user> <password> https://broker.example.test; cf update-service-broker "$1" "$2" "$3" "$4"`,
		},
		{
			"auth",
			"cf auth fakecfadmin fakecfpass",
			"cf auth [withheld] [withheld]",
		},
		{
			"auth with an origin",
			"cf auth fakecfadmin 'fake cf pass' --origin uaa",
			"cf auth [withheld] [withheld] --origin uaa",
		},
		{
			"login",
			"cf login -a https://api.example.test -u fakecfadmin -p fakecfpass -o system -s system --skip-ssl-validation",
			"cf login -a https://api.example.test -u [withheld] -p [withheld] -o system -s system --skip-ssl-validation",
		},
		{
			"login with joined values",
			"cf login -a https://api.example.test -u=fakecfadmin --password=fakecfpass",
			"cf login -a https://api.example.test -u=[withheld] --password=[withheld]",
		},
		{
			"a path to cf and a second command",
			"/usr/local/bin/cf auth fakecfadmin fakecfpass && cf create-service-broker sb fakebrokeruser fakebrokerpass https://broker.example.test",
			"/usr/local/bin/cf auth [withheld] [withheld] && cf create-service-broker sb [withheld] [withheld] https://broker.example.test",
		},
		{
			"an unclosed quote",
			`cf auth fakecfadmin "fakecfpass and more`,
			`cf auth [withheld] [withheld]`,
		},
		{"no command", "Creating service broker autoscaler as admin...", "Creating service broker autoscaler as admin..."},
		{"cf auth with nothing", "cf auth", "cf auth"},
		{"a word that ends in cf", "mycf auth fakecfadmin", "mycf auth fakecfadmin"},
		{"another cf command", "cf create-service fakecfpass plan inst", "cf create-service fakecfpass plan inst"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := withholdCommandCredentials(tc.in); got != tc.want {
				t.Errorf("withholdCommandCredentials(%q)\n got %q\nwant %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestGenesisStreamWithholdsCommandCredentials(t *testing.T) {
	t.Parallel()

	j, buf := newTestJob(t)
	o := &genesisOutput{j: j, step: verbGenesisDeploy}
	s := o.stream("stdout")

	lines := []string{
		"Creating and enabling service broker:",
		"  - running cf create-service-broker autoscaler " + fakeBrokerUser + " '" + fakeBrokerPass + "' https://broker.example.test",
		"cf auth " + fakeCFUser + " " + fakeCFPass,
		"cf login -u " + fakeCFUser + " -p " + fakeCFPass,
	}

	_, err := s.Write([]byte(strings.Join(lines, "\n") + "\n"))
	must(t, err)
	o.flush()
	must(t, o.failed())

	out := outputOf(t, buf)
	for _, v := range []string{fakeBrokerUser, fakeBrokerPass, fakeCFUser, fakeCFPass} {
		if strings.Contains(strings.Join(out, "\n"), v) {
			t.Errorf("the job's log holds %s", v)
		}
	}

	got := streamLines(out, "stdout")
	if len(got) != len(lines) || got[0] != lines[0] || !strings.Contains(got[1], "cf create-service-broker autoscaler [withheld] [withheld] https://broker.example.test") {
		t.Errorf("lines %q", got)
	}
}

func TestWithholdingLogWithholdsCommandCredentials(t *testing.T) {
	t.Parallel()

	j, buf := newTestJob(t)
	l := &withholdingLog{j: j, note: stratosWithheld("secret/y/ocf/cf/stratos/db/stratos")}

	_, err := l.stream("stdout").Write([]byte("cf auth " + fakeCFUser + " " + fakeCFPass + "\n"))
	must(t, err)
	must(t, l.close())

	got := mgmtRecordsOf(t, buf).logs
	if want := []string{"stdout: cf auth [withheld] [withheld]"}; !slices.Equal(got, want) {
		t.Errorf("logs %q, want %q", got, want)
	}
}
