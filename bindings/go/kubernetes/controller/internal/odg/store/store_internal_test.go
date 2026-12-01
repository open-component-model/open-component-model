package store

import (
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConnConfigDSN(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		cfg  ConnConfig
		want ConnConfig // what pgx reads back from the DSN
	}{
		{
			name: "plain",
			cfg:  ConnConfig{Host: "odg-postgres", Port: 5432, Database: "odg", SSLMode: "verify-full"},
			want: ConnConfig{Host: "odg-postgres", Port: 5432, Database: "odg"},
		},
		{
			name: "values with spaces, quotes and backslashes stay one value",
			cfg:  ConnConfig{Host: "db.example.org", Port: 6432, Database: `o'd g\x sslmode=disable`, SSLMode: "require"},
			want: ConnConfig{Host: "db.example.org", Port: 6432, Database: `o'd g\x sslmode=disable`},
		},
		{
			name: "the default port",
			cfg:  ConnConfig{Host: "localhost", Database: "odg"},
			want: ConnConfig{Host: "localhost", Port: 5432, Database: "odg"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			parsed, err := pgxpool.ParseConfig(tt.cfg.dsn())
			require.NoError(t, err)
			assert.Equal(t, tt.want.Host, parsed.ConnConfig.Host)
			assert.EqualValues(t, tt.want.Port, parsed.ConnConfig.Port)
			assert.Equal(t, tt.want.Database, parsed.ConnConfig.Database)
			if tt.cfg.SSLMode == "require" || tt.cfg.SSLMode == "verify-full" {
				require.NotNil(t, parsed.ConnConfig.TLSConfig, "the TLS mode took effect")
			}
			if tt.cfg.SSLMode == "verify-full" {
				assert.Equal(t, tt.cfg.Host, parsed.ConnConfig.TLSConfig.ServerName, "the certificate is verified against the host")
			}
		})
	}
}

func TestPageTokens(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 1, 10, 30, 0, 123456000, time.UTC)

	token := pageToken("events", formatTokenTime(at), "42")
	parts, err := parsePageToken("events", token, 2)
	require.NoError(t, err)
	require.Len(t, parts, 2)
	gotAt, err := parseTokenTime(parts[0])
	require.NoError(t, err)
	assert.True(t, at.Equal(gotAt), "a time survives with its microseconds")
	gotID, err := parseTokenInt(parts[1])
	require.NoError(t, err)
	assert.EqualValues(t, 42, gotID)

	none, err := parsePageToken("events", "", 2)
	require.NoError(t, err)
	assert.Nil(t, none, "no token is the first page")

	for name, bad := range map[string]struct {
		list, token string
		parts       int
	}{
		"not base64":              {"events", "%%%", 2},
		"the token of another":    {"tasks", token, 2},
		"another number of parts": {"events", token, 1},
		"too few parts":           {"policies", pageToken("policies", "7"), 2},
	} {
		_, err := parsePageToken(bad.list, bad.token, bad.parts)
		require.ErrorIs(t, err, ErrInvalidPageToken, name)
	}
	_, err = parseTokenInt("seven")
	require.ErrorIs(t, err, ErrInvalidPageToken)
	_, err = parseTokenTime("yesterday")
	require.ErrorIs(t, err, ErrInvalidPageToken)

	// A policy id may hold anything its pattern allows.
	parts, err = parsePageToken("policies", pageToken("policies", "12", "prod-eu-1.team_a.app"), 2)
	require.NoError(t, err)
	assert.Equal(t, []string{"12", "prod-eu-1.team_a.app"}, parts)
}

func TestPageLimit(t *testing.T) {
	t.Parallel()
	assert.Equal(t, DefaultPageSize, Page{}.limit())
	assert.Equal(t, DefaultPageSize, Page{Size: -3}.limit())
	assert.Equal(t, 7, Page{Size: 7}.limit())
	assert.Equal(t, MaxPageSize, Page{Size: MaxPageSize + 1}.limit())
}

func TestTenants(t *testing.T) {
	t.Parallel()
	assert.Nil(t, AllTenants().arg(), "no restriction is a NULL argument")
	assert.Equal(t, []string{}, Tenants{}.arg(), "the zero value restricts to nothing")
	assert.Equal(t, []string{}, OnlyTenants().arg())
	assert.Equal(t, []string{"a", ""}, OnlyTenants("a", "").arg())
}

func TestLoadMigrations(t *testing.T) {
	t.Parallel()

	t.Run("the embedded migrations are consecutive", func(t *testing.T) {
		t.Parallel()
		migrations, err := loadMigrations(migrationFiles)
		require.NoError(t, err)
		require.NotEmpty(t, migrations)
		for i, m := range migrations {
			assert.Equal(t, i+1, m.version)
			assert.NotEmpty(t, m.sql)
		}
		assert.Equal(t, "0001_init.sql", migrations[0].name)
	})

	file := func(sql string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(sql)} }
	t.Run("ordered by version, not by name", func(t *testing.T) {
		t.Parallel()
		migrations, err := loadMigrations(fstest.MapFS{
			"migrations/0002_b.sql": file("SELECT 2"), "migrations/0001_z.sql": file("SELECT 1"), "migrations/0003_a.sql": file("SELECT 3"),
		})
		require.NoError(t, err)
		require.Len(t, migrations, 3)
		assert.Equal(t, []string{"SELECT 1", "SELECT 2", "SELECT 3"}, []string{migrations[0].sql, migrations[1].sql, migrations[2].sql})
	})

	for name, files := range map[string]fstest.MapFS{
		"a gap":             {"migrations/0001_a.sql": file("x"), "migrations/0003_c.sql": file("x")},
		"a version twice":   {"migrations/0001_a.sql": file("x"), "migrations/0001_b.sql": file("x")},
		"not starting at 1": {"migrations/0002_a.sql": file("x")},
		"no version":        {"migrations/init.sql": file("x")},
		"another file":      {"migrations/0001_a.sql": file("x"), "migrations/README.md": file("x")},
		"no directory":      {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := loadMigrations(files)
			require.Error(t, err)
		})
	}
}

func TestIsUUID(t *testing.T) {
	t.Parallel()
	assert.True(t, isUUID("0b0e7f3c-1c4a-4a53-9d53-9b6d4a2f0c11"))
	assert.True(t, isUUID("0B0E7F3C-1C4A-4A53-9D53-9B6D4A2F0C11"))
	for _, bad := range []string{"", "0b0e7f3c1c4a4a539d539b6d4a2f0c11", "0b0e7f3c-1c4a-4a53-9d53-9b6d4a2f0cZZ", "0b0e7f3c-1c4a-4a53-9d53-9b6d4a2f0c1", "0b0e7f3c-1c4a-4a53-9d539-b6d4a2f0c11"} {
		assert.False(t, isUUID(bad), bad)
	}
}

func TestPartitionMonths(t *testing.T) {
	t.Parallel()
	// The month of an instant is its month in UTC, whatever zone the time is in.
	kiritimati := time.FixedZone("LINT", 14*3600)
	newYearThere := time.Date(2027, 1, 1, 3, 0, 0, 0, kiritimati) // still December 31 in UTC
	assert.Equal(t, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), monthOf(newYearThere))
	assert.Equal(t, "202612", monthOf(newYearThere).Format(partitionSuffix))
	require.NoError(t, checkPartitioned(TableScans))
	require.NoError(t, checkPartitioned(TableEvents))
	require.Error(t, checkPartitioned("findings"))
}
