package drivers

import (
	"testing"
)

func Test_cephobject_ValidateBucketKey(t *testing.T) {
	tests := []struct {
		name    string
		keyName string
		creds   S3Credentials
		role    string
		wantErr bool
	}{
		{name: "Generated credentials", keyName: "admin-key", role: "admin"},
		{name: "Supplied credentials", keyName: "ro_key.1", creds: S3Credentials{AccessKey: "lxd123.foo.ro", SecretKey: "p@ss/word+="}, role: "read-only"},
		{name: "Empty key name", keyName: "", role: "admin", wantErr: true},
		{name: "Invalid role", keyName: "key", role: "foo", wantErr: true},
		{name: "Key name with colon", keyName: "lxd-admin:key", role: "admin", wantErr: true},
		{name: "Key name with leading hyphen", keyName: "--purge-data", role: "admin", wantErr: true},
		{name: "Key name with space", keyName: "my key", role: "admin", wantErr: true},
		{name: "Access key with leading hyphen", keyName: "key", creds: S3Credentials{AccessKey: "-key"}, role: "admin", wantErr: true},
		{name: "Access key with slash", keyName: "key", creds: S3Credentials{AccessKey: "a/b"}, role: "admin", wantErr: true},
		{name: "Access key with comma", keyName: "key", creds: S3Credentials{AccessKey: "a,b"}, role: "admin", wantErr: true},
		{name: "Secret key with leading hyphen", keyName: "key", creds: S3Credentials{SecretKey: "--conf=/tmp/x"}, role: "admin", wantErr: true},
		{name: "Secret key with whitespace", keyName: "key", creds: S3Credentials{SecretKey: "pass word"}, role: "admin", wantErr: true},
		{name: "Secret key with newline", keyName: "key", creds: S3Credentials{SecretKey: "pass\nword"}, role: "admin", wantErr: true},
	}

	d := &cephobject{}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := d.ValidateBucketKey(tt.keyName, tt.creds, tt.role)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateBucketKey() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
