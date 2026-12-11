package transpile_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	schema "github.com/coreos/ignition/v2/butane/config/flatcar/v1_1"
	"github.com/flatcar/butane-init"
	"github.com/goccy/go-yaml"
)

func TestTranspileMountsProtectCommandPaths(t *testing.T) {
	for _, commands := range []string{"", "bootcmd: ['echo boot']\nruncmd: ['echo run']\n"} {
		for _, where := range []string{
			"/opt", "/opt/butane-init", "/opt/butane-init/runcmd.sh",
			"/var/lib", "/var/lib/butane-init", "/var/lib/butane-init/sem",
			"/var/lib/butane-init/sem/machine/runcmd",
		} {
			t.Run(fmt.Sprintf("%s/commands=%t", where, commands != ""), func(t *testing.T) {
				input := "#cloud-config\nmounts: [[LABEL=data, " + where + "]]\n" + commands
				out, err := transpile.Transpile([]byte(input))
				var problems transpile.ValidationErrors
				if !errors.As(err, &problems) || len(problems) != 1 || out != nil {
					t.Fatalf("expected one validation error and no output; got %v, %s", err, out)
				}

				if problems[0].Path != "mounts[0][1]" || problems[0].Line != 2 || problems[0].Column == 0 || !strings.Contains(problems[0].Message, "reserved command") {
					t.Fatalf("expected located command-path error; got %+v", problems[0])
				}
			})
		}
	}

	for _, where := range []string{"/opt/data", "/var/lib/etcddisk", "/opt/butane-init-data", "/var/lib/butane-init-data"} {
		t.Run(where, func(t *testing.T) {
			input := "#cloud-config\nmounts: [[LABEL=data, " + where + "]]\nruncmd: ['echo run']\n"
			if _, err := transpile.Transpile([]byte(input)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTranspileAllStanzas(t *testing.T) {
	input := `#cloud-config
users:
  - name: alice
    ssh_authorized_keys: [example-key]
    sudo: ALL=(ALL) NOPASSWD:ALL
ntp:
  servers: [time.example.com]
write_files:
  - path: /etc/bootstrap-config
    content: bootstrap
bootcmd: ['echo boot']
runcmd: ['test -d /var/lib/etcddisk']
disk_setup:
  /dev/nvme1n1:
    table_type: gpt
    layout: true
fs_setup:
  - device: /dev/nvme1n1
    partition: 1
    filesystem: ext4
    label: etcd_disk
mounts:
  - [LABEL=etcd_disk, /var/lib/etcddisk]
`
	out, err := transpile.Transpile([]byte(input))
	if err != nil {
		t.Fatal(err)
	}

	var config schema.Config
	if err := yaml.Unmarshal(out, &config); err != nil {
		t.Fatal(err)
	}

	if len(config.Passwd.Users) != 1 || config.Passwd.Users[0].Name != "alice" || len(config.Passwd.Users[0].SSHAuthorizedKeys) != 1 {
		t.Fatalf("missing configured user: %+v", config.Passwd.Users)
	}

	if len(config.Storage.Disks) != 1 || config.Storage.Disks[0].Device != "/dev/nvme1n1" || len(config.Storage.Disks[0].Partitions) != 1 || config.Storage.Disks[0].Partitions[0].Number != 1 {
		t.Fatalf("missing disk partition: %+v", config.Storage.Disks)
	}

	if len(config.Storage.Filesystems) != 1 {
		t.Fatalf("expected one filesystem: %+v", config.Storage.Filesystems)
	}
	fs := config.Storage.Filesystems[0]
	if fs.Device != "/dev/nvme1n1p1" || fs.Format == nil || *fs.Format != "ext4" || fs.Label == nil || *fs.Label != "etcd_disk" || fs.WithMountUnit != nil && *fs.WithMountUnit {
		t.Fatalf("unexpected filesystem: %+v", fs)
	}

	files := map[string]string{}
	for _, file := range config.Storage.Files {
		if file.Contents.Inline != nil {
			files[file.Path] = *file.Contents.Inline
		}
	}
	for filename, want := range map[string]string{
		"/etc/sudoers.d/alice":                              "alice ALL=(ALL) NOPASSWD:ALL",
		"/etc/systemd/timesyncd.conf.d/60-butane-init.conf": "NTP=time.example.com",
		"/etc/bootstrap-config":                             "bootstrap",
		"/opt/butane-init/bootcmd.sh":                       "echo boot",
		"/opt/butane-init/runcmd.sh":                        "test -d /var/lib/etcddisk",
	} {
		if !strings.Contains(files[filename], want) {
			t.Errorf("%s missing expected content %q", filename, want)
		}
	}

	units := map[string]string{}
	for _, unit := range config.Systemd.Units {
		if unit.Enabled == nil || !*unit.Enabled || unit.Contents == nil {
			t.Fatalf("expected enabled unit with contents: %+v", unit)
		}
		units[unit.Name] = *unit.Contents
	}
	if len(units) != 3 {
		t.Fatalf("expected two command units and one mount unit: %+v", units)
	}
	for name, expected := range map[string][]string{
		"butane-init-bootcmd.service": {"ExecStart=/opt/butane-init/bootcmd.sh"},
		"butane-init-runcmd.service":  {"ExecStart=/opt/butane-init/runcmd.sh", "ConditionPathExists=!/var/lib/butane-init/sem/%m/runcmd"},
		"var-lib-etcddisk.mount":      {"What=/dev/disk/by-label/etcd_disk", "Where=/var/lib/etcddisk", "Before=butane-init-runcmd.service", "WantedBy=remote-fs.target"},
	} {
		for _, want := range expected {
			if !strings.Contains(units[name], want) {
				t.Errorf("%s missing %q", name, want)
			}
		}
	}
}

func TestTranspileMounts(t *testing.T) {
	// Rendered by Cluster API's mounts template, which leaves every value unquoted.
	input := `#cloud-config
mounts:
  - - LABEL=etcd_disk
    - /var/lib/etcddisk
    
  - - /dev/nvme1n1p1
    - /mnt/data-1
    - xfs
    - noatime,x-systemd.after=data-ready.service,nofail,fail
    - 0
    - 0
    
  - - UUID=0a1b2c3d-0000-4000-8000-00000000abcd
    - /srv/.cache
    - ext4
    - defaults
    
`
	out, err := transpile.Transpile([]byte(input))
	if err != nil {
		t.Fatal(err)
	}

	var config schema.Config
	if err := yaml.Unmarshal(out, &config); err != nil {
		t.Fatal(err)
	}

	want := []struct{ name, contents string }{
		{`var-lib-etcddisk.mount`, `[Unit]
Before=butane-init-runcmd.service
After=cloud-init-network.service
Requires=systemd-fsck@dev-disk-by\x2dlabel-etcd_disk.service
After=systemd-fsck@dev-disk-by\x2dlabel-etcd_disk.service

[Mount]
What=/dev/disk/by-label/etcd_disk
Where=/var/lib/etcddisk
Options=defaults,nofail,x-systemd.after=cloud-init-network.service,_netdev

[Install]
WantedBy=remote-fs.target
`},
		{`mnt-data\x2d1.mount`, `[Unit]
Before=butane-init-runcmd.service
After=data-ready.service

[Mount]
What=/dev/nvme1n1p1
Where=/mnt/data-1
Type=xfs
Options=noatime,x-systemd.after=data-ready.service,nofail,fail

[Install]
RequiredBy=local-fs.target
`},
		// systemd only escapes a dot at the start of the whole unit name.
		{`srv-.cache.mount`, `[Unit]
Before=butane-init-runcmd.service
Requires=systemd-fsck@dev-disk-by\x2duuid-0a1b2c3d\x2d0000\x2d4000\x2d8000\x2d00000000abcd.service
After=systemd-fsck@dev-disk-by\x2duuid-0a1b2c3d\x2d0000\x2d4000\x2d8000\x2d00000000abcd.service

[Mount]
What=/dev/disk/by-uuid/0a1b2c3d-0000-4000-8000-00000000abcd
Where=/srv/.cache
Type=ext4

[Install]
RequiredBy=local-fs.target
`},
	}

	if len(config.Systemd.Units) != len(want) || len(config.Storage.Files) != 0 || len(config.Storage.Filesystems) != 0 {
		t.Fatalf("expected only %d mount units, got:\n%s", len(want), out)
	}

	for i, unit := range config.Systemd.Units {
		if unit.Name != want[i].name || unit.Enabled == nil || !*unit.Enabled || unit.Contents == nil || *unit.Contents != want[i].contents {
			t.Errorf("unit %d = %s enabled=%v:\n%v\nwant %s:\n%s", i, unit.Name, unit.Enabled, unit.Contents, want[i].name, want[i].contents)
		}
	}

	short, err := transpile.Transpile([]byte("#cloud-config\nmounts: [[LABEL=etcd_disk, /var/lib/etcddisk]]\n"))
	if err != nil {
		t.Fatal(err)
	}

	explicit, err := transpile.Transpile([]byte("#cloud-config\nmounts: [[LABEL=etcd_disk, /var/lib/etcddisk, auto, 'defaults,nofail,x-systemd.after=cloud-init-network.service,_netdev', '0', '2']]\n"))
	if err != nil || string(short) != string(explicit) {
		t.Fatalf("default fields differ: %v\n%s\nwant:\n%s", err, explicit, short)
	}
}

func TestTranspileEmptyMounts(t *testing.T) {
	out, err := transpile.Transpile([]byte("#cloud-config\nmounts: []\n"))
	if err != nil || string(out) != "version: 1.1.0\nvariant: flatcar\n" {
		t.Fatalf("expected no units: %v\n%s", err, out)
	}
}

func TestTranspileRejectsInvalidMounts(t *testing.T) {
	tests := []struct {
		name   string
		stanza string
		path   string
	}{
		{"null stanza", "mounts: null", "mounts"},
		{"stanza must be a list", "mounts: {}", "mounts"},
		{"entry must be a list", "mounts: [LABEL=data]", "mounts[0]"},
		{"device without mount point", "mounts: [[LABEL=data]]", "mounts[0]"},
		{"more than six fields", "mounts: [[LABEL=data, /data, auto, defaults, 0, 2, extra]]", "mounts[0]"},
		{"null field", "mounts: [[LABEL=data, null]]", "mounts[0][1]"},
		{"numeric device", "mounts: [[0, /data]]", "mounts[0][0]"},
		{"numeric options", "mounts: [[LABEL=data, /data, auto, 0]]", "mounts[0][3]"},
		{"datasource alias", "mounts: [[ephemeral0, /mnt]]", "mounts[0][0]"},
		{"short device name", "mounts: [[sdb1, /data]]", "mounts[0][0]"},
		{"whole disk", "mounts: [[/dev/sdb, /data]]", "mounts[0][0]"},
		{"whole NVMe namespace", "mounts: [[/dev/nvme1n1, /data]]", "mounts[0][0]"},
		{"symlink that can name a whole disk", "mounts: [[/dev/disk/by-id/virtio-data, /data]]", "mounts[0][0]"},
		{"network filesystem", "mounts: [['server:/export', /data]]", "mounts[0][0]"},
		{"label needing escapes", "mounts: [['LABEL=my disk', /data]]", "mounts[0][0]"},
		{"relative mount point", "mounts: [[LABEL=data, data]]", "mounts[0][1]"},
		{"root mount point", "mounts: [[LABEL=data, /]]", "mounts[0][1]"},
		{"trailing slash", "mounts: [[LABEL=data, /data/]]", "mounts[0][1]"},
		{"parent component", "mounts: [[LABEL=data, /data/../srv]]", "mounts[0][1]"},
		{"mount point needing escapes", "mounts: [[LABEL=data, '/data%n']]", "mounts[0][1]"},
		{"read-only usr", "mounts: [[LABEL=data, /usr/local]]", "mounts[0][1]"},
		{"symlinked runtime path", "mounts: [[LABEL=data, /var/run/data]]", "mounts[0][1]"},
		{"var itself", "mounts: [[LABEL=data, /var]]", "mounts[0][1]"},
		{"hides default home", "mounts: [[LABEL=data, /home]]\nusers: [{name: alice}]", "mounts[0][1]"},
		{"hides explicit home", "mounts: [[LABEL=data, /srv]]\nusers: [{name: alice, homedir: /srv/alice}]", "mounts[0][1]"},
		{"duplicate mount point", "mounts: [[LABEL=a, /data], [LABEL=b, /data]]", "mounts[1][1]"},
		{"swap", "mounts: [[LABEL=swap, /swap, swap]]", "mounts[0][2]"},
		{"network type", "mounts: [[LABEL=data, /data, nfs]]", "mounts[0][2]"},
		{"noauto", "mounts: [[LABEL=data, /data, auto, 'defaults,noauto']]", "mounts[0][3]"},
		{"other systemd option", "mounts: [[LABEL=data, /data, auto, 'x-systemd.requires=foo.service']]", "mounts[0][3]"},
		{"after without unit suffix", "mounts: [[LABEL=data, /data, auto, 'x-systemd.after=foo']]", "mounts[0][3]"},
		{"option needing escapes", "mounts: [[LABEL=data, /data, auto, 'defaults,x%n']]", "mounts[0][3]"},
		{"empty option", "mounts: [[LABEL=data, /data, auto, 'defaults,,nofail']]", "mounts[0][3]"},
		{"dump", "mounts: [[LABEL=data, /data, auto, defaults, 1]]", "mounts[0][4]"},
		{"pass out of range", "mounts: [[LABEL=data, /data, auto, defaults, 0, 3]]", "mounts[0][5]"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := transpile.Transpile([]byte("#cloud-config\n" + tt.stanza + "\n"))

			var problems transpile.ValidationErrors
			if !errors.As(err, &problems) || len(problems) != 1 || out != nil {
				t.Fatalf("expected one validation error and no output; got %v, %s", err, out)
			}

			if problems[0].Path != tt.path || problems[0].Line != 2 || problems[0].Column == 0 {
				t.Fatalf("expected located error for %s; got %+v", tt.path, problems[0])
			}
		})
	}
}

func TestTranspileMountsAllowHidingWriteFiles(t *testing.T) {
	// cloud-init writes files before mounting too, so the mount hides them in both.
	input := "#cloud-config\nwrite_files: [{path: /data/seed, content: x}]\nmounts: [[LABEL=data, /data]]\n"
	out, err := transpile.Transpile([]byte(input))
	if err != nil || !strings.Contains(string(out), "data.mount") {
		t.Fatalf("expected a mount over a written file: %v\n%s", err, out)
	}
}

func TestTranspileMountsProtectSSHKeys(t *testing.T) {
	for _, tt := range []struct {
		name, user, mount string
		reject            bool
	}{
		{"default home", "name: alice, ssh_authorized_keys: [example-key]", "/home/alice/.ssh", true},
		{"explicit home", "name: alice, homedir: /srv/alice, ssh_authorized_keys: [example-key]", "/srv/alice/.ssh", true},
		{"key directory", "name: alice, ssh_authorized_keys: [example-key]", "/home/alice/.ssh/authorized_keys.d", true},
		{"unrelated directory", "name: alice, ssh_authorized_keys: [example-key]", "/home/alice/data", false},
		{"no configured keys", "name: alice", "/home/alice/.ssh", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := "#cloud-config\nmounts: [[LABEL=data, " + tt.mount + "]]\nusers: [{" + tt.user + "}]\n"
			out, err := transpile.Transpile([]byte(input))
			if !tt.reject {
				if err != nil {
					t.Fatal(err)
				}
				return
			}

			var problems transpile.ValidationErrors
			if !errors.As(err, &problems) || len(problems) != 1 || out != nil {
				t.Fatalf("expected one validation error and no output; got %v, %s", err, out)
			}

			if problems[0].Path != "mounts[0][1]" || problems[0].Line != 2 || problems[0].Column == 0 {
				t.Fatalf("expected located mount-point error; got %+v", problems[0])
			}
		})
	}
}

func TestTranspileRejectsMountQuotaOptions(t *testing.T) {
	for _, option := range []string{
		"quota", "usrquota", "grpquota", "prjquota",
		"usrjquota", "grpjquota", "usrjquota=aquota.user", "grpjquota=aquota.group",
	} {
		t.Run(option, func(t *testing.T) {
			input := "#cloud-config\nmounts: [[LABEL=data, /data, ext4, 'defaults," + option + "', 0, 0]]\n"
			out, err := transpile.Transpile([]byte(input))

			var problems transpile.ValidationErrors
			if !errors.As(err, &problems) || len(problems) != 1 || out != nil {
				t.Fatalf("expected one validation error and no output; got %v, %s", err, out)
			}

			if problems[0].Path != "mounts[0][3]" || problems[0].Line != 2 || problems[0].Column == 0 || !strings.Contains(problems[0].Message, "quota option") {
				t.Fatalf("expected located quota-option error; got %+v", problems[0])
			}
		})
	}
}
