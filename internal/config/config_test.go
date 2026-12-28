// SPDX-License-Identifier: Apache-2.0

package config

import (
	"strings"
	"testing"

	"github.com/spf13/pflag"
)

func load(t *testing.T, args ...string) (*Config, error) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", "/state")
	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	AddFlags(flags)
	if err := flags.Parse(args); err != nil {
		t.Fatal(err)
	}
	return Load(flags)
}

func TestDefaultsAndEnvironment(t *testing.T) {
	t.Setenv("FACTORY_BOOTSTRAP_ADMIN", "user:a,mtls:B")
	c, err := load(t)
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != "127.0.0.1:17400" || c.DB != "/state/factory/factory.db" || c.DataDir != "/state/factory/data" ||
		len(c.BootstrapAdmins) != 2 || c.BootstrapAdmins[1].Name != "b" {
		t.Errorf("%+v", c)
	}
}

func TestRefusesHalfSettings(t *testing.T) {
	s3 := "--s3-endpoint=https://s3.example --s3-bucket=b --s3-access-key-id=i --s3-secret-key-file=f"
	if _, err := load(t, strings.Fields(s3)...); err != nil {
		t.Errorf("complete s3 settings: %v", err)
	}
	if c, err := load(t, strings.Fields(s3+" --s3-encryption-key-file=k")...); err != nil || c.S3.EncryptionKeyFile != "k" {
		t.Errorf("with a key ring: %v", err)
	}
	for _, args := range []string{
		"--tls-cert=x", "--mtls-addr=:1", "--s3-bucket=b", "--s3-encryption-key-file=k", "--s3-endpoint=https://s3.example", strings.Replace(s3, "https", "http", 1),
		"--public-url=http://registry.example", "--oidc-issuer=https://id.example", "--oidc-issuer=http://id.example --oidc-audiences=a",
		"--hive-ca-cert=x", "--bootstrap-admin=key:x", "--bootstrap-admin=project:x", "--port=0",
	} {
		if _, err := load(t, strings.Fields(args)...); err == nil {
			t.Errorf("took %s", args)
		}
	}
}
