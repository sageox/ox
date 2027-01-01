package secretguard

import (
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

// Synthetic: no credential here was ever issued.
const databasePassword = "zq7Xw2Lm9Rt4"

func TestDatabaseURLPasswordIsRefused(t *testing.T) {
	for name, input := range map[string]string{
		"postgres":             "postgres://app:" + databasePassword + "@db.internal/x",
		"postgresql":           "postgresql://app:" + databasePassword + "@db.internal:5432/x?sslmode=require",
		"mysql":                "mysql://app:" + databasePassword + "@db.internal/x",
		"mongodb":              "mongodb://app:" + databasePassword + "@a.internal:27017,b.internal:27017/x",
		"mongodb+srv":          "mongodb+srv://app:" + databasePassword + "@cluster.internal",
		"redis, no user":       "redis://:" + databasePassword + "@cache.internal:6379/0",
		"amqp":                 "amqp://app:" + databasePassword + "@queue.internal/vhost",
		"mssql, domain user":   `mssql://CORP\nathan:` + databasePassword + "@db.internal",
		"upper-case scheme":    "POSTGRES://app:" + databasePassword + "@db.internal/x",
		"no host":              "postgres://app:" + databasePassword + "@/x?host=/cloudsql/instance",
		"at sign in password":  "postgres://app:pa@" + databasePassword + "@db.internal/x",
		"percent-encoded":      "postgres://app:" + databasePassword + "%2F%40@db.internal/x",
		"plain word":           "postgres://app:letmein@db.internal/x",
		"default value":        "postgres://app:${PGPASS:-" + databasePassword + "}@db.internal/x",
		"marker beside secret": "postgres://app:[REDACTED_SECRET]" + databasePassword + "@db.internal/x",
		"looks like localhost": "postgres://app:" + databasePassword + "@localhost.internal/x",
		"one host not local":   "mongodb://app:" + databasePassword + "@localhost:27017,b.internal:27017/x",
		"in prose":             "Run psql 'postgres://app:" + databasePassword + "@db.internal/x' first.",
		"environment":          "DATABASE_URL=postgres://app:" + databasePassword + "@db.internal/x",
		"after a local URL":    "redis://localhost:6379,postgres://app:" + databasePassword + "@db.internal/x",
		"redis over TLS":       "rediss://:" + databasePassword + "@cache.internal:6380/0",
		"amqp over TLS":        "amqps://app:" + databasePassword + "@queue.internal/vhost",
		"postgres driver":      "postgresql+psycopg2://app:" + databasePassword + "@db.internal/x",
		"mysql driver":         "mysql+pymysql://app:" + databasePassword + "@db.internal/x",
		"listed after local":   "redis://:pw@localhost:6379,redis://:" + databasePassword + "@b.internal:6379",
		"listed after example": "redis://:password@a.internal:6379,redis://:" + databasePassword + "@b.internal:6379",
		"listed before a URL":  "postgres://app:" + databasePassword + "@db.internal,postgres://localhost/x",
		"templated user":       "postgres://${PGUSER:-app}:" + databasePassword + "@db.internal/x",
		"PowerShell user":      "postgres://${env:PGUSER}:" + databasePassword + "@db.internal/x",
		"both defaults":        "postgres://${PGUSER:-app}:${PGPASS:-" + databasePassword + "}@db.internal/x",
		"default user:pass":    "postgres://${LOGIN:-app:" + databasePassword + "}@db.internal/x",
		"text after reference": "postgres://app:${env:PGPASSWORD}" + databasePassword + "@db.internal/x",
		"remote host option":   "postgres://app:" + databasePassword + "@localhost/x?host=db.internal",
		"remote address":       "postgresql://app:" + databasePassword + "@localhost?sslmode=require&hostaddr=10.0.0.7",
		"address beats host":   "postgres://app:" + databasePassword + "@localhost/x?hostaddr=10.0.0.7&host=localhost",
		"one option not local": "postgres://app:" + databasePassword + "@localhost/x?host=localhost,db.internal",
		"driver, host option":  "postgresql+psycopg2://app:" + databasePassword + "@localhost/x?host=db.internal",
		"encoded host option":  "postgres://app:" + databasePassword + "@localhost/x?%68ost=localhost%2Edb.internal",
		"option in HTML":       "postgres://app:" + databasePassword + "@localhost/x?a=b&amp;host=db.internal",
		"IPv6 short option":    "postgres://app:" + databasePassword + "@localhost/x?hostaddr=::1:2",
		"URL in an option":     "postgres://app:" + databasePassword + "@localhost/x?application_name=postgres://worker&host=db.internal",
		"driver in an option":  "postgres://app:" + databasePassword + "@localhost/x?application_name=mysql+pymysql://worker&host=db.internal",
		"empty address entry":  "postgres://app:" + databasePassword + "@localhost/x?host=localhost,db.internal&hostaddr=127.0.0.1,",
		"local address too":    "postgres://app:" + databasePassword + "@localhost/x?hostaddr=127.0.0.1&host=db.internal",
		"repeated option":      "postgres://app:" + databasePassword + "@localhost/x?host=db.internal&host=localhost",
		"nested, own option":   "postgres://localhost/x?a=postgres://app:" + databasePassword + "@localhost/x?host=db.internal",
		"Cloud SQL, localhost": "postgres://app:" + databasePassword + "@localhost/x?host=/cloudsql/project:region:instance",
		"Cloud SQL, no host":   "postgresql://app:" + databasePassword + "@/x?sslmode=disable&host=/cloudsql/project:region:instance",
		"Cloud SQL, encoded":   "postgres://app:" + databasePassword + "@localhost/x?host=%2Fcloudsql%2Fproject%3Aregion%3Ainstance",
		"Cloud SQL, directory": "postgres://app:" + databasePassword + "@localhost/x?host=/tmp/cloudsql/project:region:instance",
		"Cloud SQL, any path":  "postgres://app:" + databasePassword + "@localhost/x?host=/tmp/cloudsql-proxy-tmp/project:region:instance",
		"Cloud SQL, MySQL":     "mysql+pymysql://app:" + databasePassword + "@localhost/x?unix_socket=/cloudsql/project:region:instance",
		"Cloud SQL, MySQL enc": "mysql://app:" + databasePassword + "@localhost/x?charset=utf8&unix_socket=%2Fcloudsql%2Fproject%3Aregion%3Ainstance",
		"Cloud SQL, authority": "postgres://app:" + databasePassword + "@%2Fcloudsql%2Fproject%3Aregion%3Ainstance/x",
		"IPv6 host":            "postgres://app:" + databasePassword + "@[::1:2:3]:5432/x",
		"IPv6 address option":  "postgres://app:" + databasePassword + "@localhost/x?hostaddr=::1:2:3",
		"encoded host":         "postgres://app:" + databasePassword + "@localhost%2Edb.internal/x",
		"encoded host list":    "postgres://app:" + databasePassword + "@localhost%2Cdb.internal/x",
		"text after $env":      "rediss://:$env:REDIS_PASSWORD-" + databasePassword + "@cache.internal:6380/0",
		"after a placeholder":  "postgres://user:password@db/x postgres://app:" + databasePassword + "@db.internal/x",
	} {
		t.Run(name, func(t *testing.T) {
			record, err := json.Marshal(map[string]string{"content": input})
			if err != nil {
				t.Fatal(err)
			}
			nested, err := json.Marshal(map[string]string{"tool_output": string(record)})
			if err != nil {
				t.Fatal(err)
			}
			for shape, text := range map[string]string{
				"text": input, "json": string(record), "nested json": string(nested),
				"jsonl": string(record) + "\n" + string(record) + "\n",
			} {
				err := ValidateContent("content", []byte(text))
				if err == nil {
					t.Fatalf("%s: accepted", shape)
				}
				if strings.Contains(err.Error(), databasePassword) || strings.Contains(err.Error(), "app") {
					t.Fatalf("%s: the error repeats the content", shape)
				}
				out, found := RedactText(text)
				if !slices.Contains(found, "database-url-password") {
					t.Errorf("%s: found %v", shape, found)
				}
				if strings.Contains(out, databasePassword) || strings.Contains(out, "letmein") {
					t.Errorf("%s: the password survived redaction", shape)
				}
				if err := ValidateContent("content", []byte(out)); err != nil {
					t.Errorf("%s: redacted output refused: %v", shape, err)
				}
			}
		})
	}
}

func TestDatabaseURLWithoutACredentialIsAccepted(t *testing.T) {
	for _, input := range []string{
		// No password.
		"postgres://db.internal:5432/x",
		"postgres://app@db.internal/x",
		"postgres://app:@db.internal/x",
		"redis://cache.internal:6379/0?owner=ops@test.sageox.ai",
		"redis://cache.internal:6379 owner ops@test.sageox.ai",
		`["redis://cache.internal:6379","ops@test.sageox.ai"]`,
		`redis://cache.internal:6379\nops@test.sageox.ai`,
		"postgres:// takes user:password@host",
		// Placeholders.
		"postgres://user:password@db.internal/x",
		"postgres://user:pass@host/x",
		"postgres://u:p@h/x",
		"postgres://app:<password>@db.internal/x",
		"postgres://app:<db-password>@db.internal/x",
		"<code>postgres://app:&lt;password&gt;@db.internal/x</code>",
		"postgres://app:[YOUR-PASSWORD]@db.internal/x",
		"postgres://app:YOUR_PASSWORD@db.internal/x",
		"postgres://app:changeme@db.internal/x",
		"postgres://app:${DB_PASSWORD}@db.internal/x",
		"postgres://app:$DB_PASSWORD@db.internal/x",
		"postgres://app:$(DB_PASSWORD)@db.internal/x",
		"postgres://app:{password}@db.internal/x",
		"postgres://app:{{.Values.db.password}}@db.internal/x",
		"postgres://app:${process.env.DB_PASSWORD}@db.internal/x",
		"postgres://app:${PGPASS:-}@db.internal/x",
		"postgres://app:${env:PGPASSWORD}@db.internal/x",
		"rediss://:$env:REDIS_PASSWORD@cache.internal:6380/0",
		"postgres://${PGUSER:-app}:${PGPASSWORD}@db.internal/x",
		"postgres://${env:PGUSER}:${env:PGPASSWORD}@db.internal/x",
		"postgres://${PGUSER:-app}@db.internal/x",
		"postgres://%s:%s@%s/x",
		"rediss://:<password>@cache.internal:6380/0",
		"amqps://user:password@queue.internal/vhost",
		"postgresql+psycopg2://app:${DB_PASSWORD}@db.internal/x",
		"mysql+pymysql://user:password@db.internal/x",
		`postgres://[^:]+:[^@]{6,}@[a-z.]+`,
		"postgres://app:***@db.internal/x",
		"postgres://app:xxxxxxxx@db.internal/x",
		"postgres://app:...@db.internal/x",
		"postgres://app:…@db.internal/x",
		"postgres://app:••••••@db.internal/x",
		"amqp://guest:guest@queue:5672/",
		"postgres://postgres:postgres@db:5432/x",
		// Markers left by redaction.
		"postgres://app:[REDACTED]@db.internal/x",
		"postgres://app:[REDACTED_SECRET]@db.internal/x",
		"postgres://app:[REDACTED_PASSWORD]@db.internal/x",
		"url=[REDACTED_CONNECTION_STRING] ok",
		// Local addresses.
		"postgres://app:" + databasePassword + "@localhost/x",
		"postgres://app:" + databasePassword + "@LOCALHOST:5432/x",
		"postgres://app:" + databasePassword + "@127.0.0.1:5432/x",
		"postgres://app:" + databasePassword + "@[::1]:5432/x",
		"postgres://app:" + databasePassword + "@localhost:${PORT}/x",
		"mongodb://app:" + databasePassword + "@localhost:27017,127.0.0.1:27018/x",
		"postgres://app:" + databasePassword + "@localhost,postgres://db.internal/x",
		"postgres://app:" + databasePassword + "@localhost:5432,postgresql+psycopg2://app@db.internal/x",
		"postgres://app:" + databasePassword + "@localhost,postgresql+psycopg_async://app@db.internal/x",
		"postgres://app:" + databasePassword + "@localhost/x?sslmode=disable&host=&application_name=db.internal",
		"postgres://app:" + databasePassword + "@localhost/x?host=localhost&hostaddr=127.0.0.1",
		"postgres://app:" + databasePassword + "@localhost/x?hostaddr=::1",
		"Use postgres://app:" + databasePassword + "@[::1]/x?hostaddr=::1.",
		"postgres://app:" + databasePassword + "@localhost/x?host=localhost,&hostaddr=127.0.0.1,",
		"postgres://app:" + databasePassword + "@localhost/x?application_name=postgres://worker&host=localhost",
		"postgres://app:" + databasePassword + "@localhost/x?a=b;postgres://app@db.internal/x?host=db.internal",
		"postgres://app:" + databasePassword + "@localhost/x?host=/var/run/postgresql",
		"postgres://app:" + databasePassword + "@localhost/x?host=%2Fvar%2Frun%2Fpostgresql",
		"postgres://app:<password>@/x?host=/cloudsql/project:region:instance",
		"mysql+pymysql://app:" + databasePassword + "@localhost/x?unix_socket=/tmp/mysql.sock",
		"mysql+pymysql://app:" + databasePassword + "@localhost/x?host=db.internal",
		"mysql://app:" + databasePassword + "@localhost/x,mysql://app@db.internal/x?unix_socket=/cloudsql/project:region:instance",
		"mysql+pymysql://app:<password>@localhost/x?unix_socket=/cloudsql/project:region:instance",
		"postgres://app:${DB_PASSWORD}@localhost/x?host=/cloudsql/project:region:instance",
		"postgres://app:" + databasePassword + "@localhost,postgres://app@db.internal/x?host=db.internal",
		"postgres://app:" + databasePassword + "@localhost/x,postgres://app@db.internal/x?host=db.internal",
		"postgres://app:" + databasePassword + "@localhost/x and ?host=db.internal",
		"postgres://app:" + databasePassword + "@%6Cocalhost:5432/x",
		"postgres://app:" + databasePassword + "@localhost:%s/x",
		"Use postgres://app:" + databasePassword + "@localhost.",
		"(postgres://app:" + databasePassword + "@localhost), then",
		// Other schemes keep their existing handling.
		"https://db.internal/x",
	} {
		t.Run(input, func(t *testing.T) {
			// json.Marshal writes "<" as \u003c, which only the decoded pass reads back.
			record, err := json.Marshal(map[string]string{"content": input})
			if err != nil {
				t.Fatal(err)
			}
			for shape, text := range map[string]string{
				"text": input, "json": string(record), "jsonl": string(record) + "\n" + string(record) + "\n",
			} {
				if err := ValidateContent("content", []byte(text)); err != nil {
					t.Errorf("%s: %v", shape, err)
				}
				if out, _ := RedactText(text); out != text {
					t.Errorf("%s: changed to %q", shape, out)
				}
			}
		})
	}
}

// Each URL in a list is judged on its own, and a host list stays one URL.
func TestDatabaseURLListsAreMaskedInPlace(t *testing.T) {
	const second = "Hk4Vn8Pd6Ys1" // synthetic
	for input, want := range map[string]string{
		"redis://:" + databasePassword + "@a.internal:6379,redis://:" + second + "@b.internal:6379": "redis://:[REDACTED_SECRET]@a.internal:6379,redis://:[REDACTED_SECRET]@b.internal:6379",
		"mongodb://app:" + databasePassword + "@a.internal:27017,b.internal:27017/x":                "mongodb://app:[REDACTED_SECRET]@a.internal:27017,b.internal:27017/x",
		"postgres://${PGUSER:-app}:" + databasePassword + "@db.internal/x":                          "postgres://${PGUSER:-app}:[REDACTED_SECRET]@db.internal/x",
	} {
		if got, _ := RedactText(input); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

// Failure prevented: a check that rereads the line, or the rest of the text,
// once per URL. The limit is relative to one pass over plain text of the same
// size, so it holds on a slow or busy machine and under -race. The real scan
// takes up to 4 passes; a version that rereads takes 20 or more on some input.
func TestDatabaseURLScanStaysLinear(t *testing.T) {
	const size, maxPasses = 1 << 16, 10
	record, err := json.Marshal(map[string]string{"content": strings.Repeat("postgres://u:<p>@h ", size/19)})
	if err != nil {
		t.Fatal(err)
	}
	plain := strings.Repeat("x", size)
	for name, input := range map[string]string{
		"no at sign":      strings.Repeat("postgres://a:b", size/14),
		"one long URL":    "postgres://app:" + strings.Repeat("a@", size/2) + "h",
		"real passwords":  strings.Repeat("postgres://app:"+databasePassword+"@h ", size/30),
		"many hosts":      "mongodb://app:" + databasePassword + "@" + strings.Repeat("localhost,", size/10),
		"listed URLs":     strings.Repeat("redis://:"+databasePassword+"@h,", size/24),
		"templated user":  "postgres://" + strings.Repeat("${A:-b}", size/7) + ":" + databasePassword + "@h",
		"local, no space": strings.Repeat("postgres://a:"+databasePassword+"@localhost/x,", size/40),
		"local, nested":   strings.Repeat("postgres://a:"+databasePassword+"@localhost?a=", size/40),
		"local, mixed":    strings.Repeat("mysql://a:"+databasePassword+"@localhost?a=postgres://a:"+databasePassword+"@localhost?a=", size/76),
		"local, options":  strings.Repeat("postgres://a:"+databasePassword+"@localhost?a=b&", size/41),
		"jsonl":           string(record) + "\n{}\n",
		"jsonl, real":     `{"content":"` + strings.Repeat("postgres://app:"+databasePassword+"@h ", size/30) + "\"}\n{}\n",
	} {
		// The best of three: a pause of the machine must not fail the test.
		best := math.Inf(1)
		for try := 0; try < 3 && best > maxPasses; try++ {
			start := time.Now()
			databaseURL.FindStringIndex(plain)
			pass := time.Since(start)
			start = time.Now()
			redactDatabaseURL(input, map[string]bool{}, map[string]bool{})
			best = min(best, float64(time.Since(start))/float64(pass))
		}
		if best > maxPasses {
			t.Fatalf("%s: took as long as %.0f passes over plain text", name, best)
		}
	}
}
