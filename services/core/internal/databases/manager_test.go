package databases

import (
	"bytes"
	"cloudforge/core/internal/persistence"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
)

type testVault map[string]string

func (v testVault) Get(key string) (string, error) {
	if value, ok := v[key]; ok {
		return value, nil
	}
	return "", keyring.ErrNotFound
}

func (v testVault) Set(key, value string) error { v[key] = value; return nil }

func testManager(t *testing.T) *Manager {
	t.Helper()
	dir := t.TempDir()
	store, err := persistence.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.EnvironmentVault = testVault{}
	m := New(store, "test-installation-key")
	m.dockerReady, m.dockerChecked = true, true
	return m
}

func TestConcurrentReservationAndOwnership(t *testing.T) {
	m := testManager(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := m.Create(ctx, "owner", Input{Name: "Produção", Engine: "postgresql"})
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	wins := 0
	for err := range results {
		if err == nil {
			wins++
		} else if !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
	}
	if wins != 8 {
		t.Fatalf("número de reservas: %d", wins)
	}
	list, err := m.List(ctx, "owner")
	if err != nil || len(list.Databases) != 8 {
		t.Fatalf("listagem: %v %v", list, err)
	}
	first := list.Databases[0]
	if _, _, err = m.Detail("other", first.ID, time.Hour); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err = m.Change("other", first.ID, Change{Action: "delete", Confirmation: first.Name}); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err = m.Reveal("other", first.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	other, err := m.Create(ctx, "other", Input{Name: "Outro", Engine: "postgresql"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := m.get("owner", first.ID)
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.get("other", other.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.allocatePort(&a); err != nil {
		t.Fatal(err)
	}
	if err = m.allocatePort(&b); err != nil {
		t.Fatal(err)
	}
	if a.ReservedPort == 0 || b.ReservedPort == 0 || a.ReservedPort == b.ReservedPort {
		t.Fatalf("portas: %d, %d", a.ReservedPort, b.ReservedPort)
	}
	again, err := m.get("owner", first.ID)
	if err != nil || again.ReservedPort != a.ReservedPort {
		t.Fatalf("reserva persistida: %v %v", again, err)
	}
}

func TestStartAfterFailedDelete(t *testing.T) {
	m := testManager(t)
	instance, err := m.Create(context.Background(), "owner", Input{Name: "Teste", Engine: "postgresql"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := m.get("owner", instance.ID)
	if err != nil {
		t.Fatal(err)
	}
	r.Desired, r.Action, r.State = "stopped", "delete", "stopping"
	if err = m.save(r); err != nil {
		t.Fatal(err)
	}
	start := Change{Action: "start"}
	if _, err = m.Change(r.Owner, r.ID, start); !errors.Is(err, ErrConflict) {
		t.Fatalf("a exclusão em andamento deve impedir o início: %v", err)
	}
	r.State, r.Issue = "error", "Docker: falha em network"
	if err = m.save(r); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Change(r.Owner, r.ID, start); err != nil {
		t.Fatal(err)
	}
	r, err = m.get(r.Owner, r.ID)
	if err != nil || r.Action != "recover" || r.Desired != "running" || r.State != "starting" {
		t.Fatalf("recuperação não agendada: ação %q, estado %q, erro %v", r.Action, r.State, err)
	}
}

func TestCreateMemoryLimit(t *testing.T) {
	m := testManager(t)
	ctx := context.Background()
	for _, tc := range []struct {
		engine string
		input  *int
		want   int
	}{
		{"mongodb", nil, defaultMemoryMB},
		{"redis", intPointer(0), 0},
		{"mysql", intPointer(2048), 2048},
	} {
		created, err := m.Create(ctx, "owner", Input{Name: tc.engine, Engine: tc.engine, MemoryMB: tc.input})
		if err != nil {
			t.Fatal(err)
		}
		r, err := m.get("owner", created.ID)
		if err != nil || r.MemoryMB == nil || *r.MemoryMB != tc.want {
			t.Fatalf("memória persistida para %s: %v, %v", tc.engine, r.MemoryMB, err)
		}
	}
	for _, value := range []int{-1, 1, 1048577} {
		if _, err := m.Create(ctx, "owner", Input{Name: "Inválido", Engine: "postgresql", MemoryMB: &value}); err == nil {
			t.Fatalf("limite inválido aceito: %d", value)
		}
	}
}

func intPointer(value int) *int { return &value }

func TestCredentials(t *testing.T) {
	m := testManager(t)
	i, err := m.Create(context.Background(), "owner", Input{Name: "Banco", Engine: "mongodb"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := m.get("owner", i.ID)
	if err != nil {
		t.Fatal(err)
	}
	password := strings.Repeat("f", 64)
	material, err := m.issueTLS(r)
	if err != nil {
		t.Fatal(err)
	}
	s := secret{Admin: strings.Repeat("a", 64), Password: password, Reveal: true, TLS: material}
	if err = m.saveSecrets(r, s); err != nil {
		t.Fatal(err)
	}
	r.Action, r.State, r.Port, r.CredentialsPending = "", "running", 15401, true
	r.TLSValidated = true
	m.ready[r.ID] = "validated"
	if err = m.save(r); err != nil {
		t.Fatal(err)
	}
	var encoded []byte
	if err = m.db.QueryRow("SELECT secret FROM hosted_databases WHERE id=?", r.ID).Scan(&encoded); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), password) {
		t.Fatal("credencial em texto aberto")
	}
	creds, err := m.Reveal("owner", r.ID)
	if err != nil || creds.Password != password || !strings.Contains(creds.URL, "@127.0.0.1:15401/cloudforge?authSource=cloudforge") {
		t.Fatal("credencial inválida", err)
	}
	if _, err = m.Reveal("owner", r.ID); err == nil {
		t.Fatal("credencial exibida mais de uma vez")
	}
	current, _, err := m.Detail("owner", r.ID, time.Hour)
	if err != nil || current.CredentialsPending || strings.Contains(current.URL, password) {
		t.Fatal("senha exposta no detalhe", err)
	}
	if _, err = m.Credentials("other", r.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("credencial acessível por outro usuário: %v", err)
	}
	for range 2 {
		again, err := m.Credentials("owner", r.ID)
		if err != nil || again.Password != password || !strings.Contains(again.URL, password) {
			t.Fatalf("credencial indisponível após revelação inicial: %+v %v", again, err)
		}
	}
	r.State = "stopped"
	if err = m.save(r); err != nil {
		t.Fatal(err)
	}
	stoppedCreds, err := m.Credentials("owner", r.ID)
	if err != nil || stoppedCreds.Password != password {
		t.Fatalf("credencial indisponível para banco parado: %+v %v", stoppedCreds, err)
	}
	s.PendingPassword = strings.Repeat("b", 64)
	if err = m.saveSecrets(r, s); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Credentials("owner", r.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("credencial exposta durante rotação: %v", err)
	}

}

func TestLocalDatabaseMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("CREATE TABLE schema_migrations(version TEXT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	for _, migration := range []string{"001_initial.sql", "002_databases.sql"} {
		data, err := os.ReadFile(filepath.Join("..", "persistence", "migrations", migration))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(string(data)); err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec("INSERT INTO schema_migrations VALUES(?)", migration); err != nil {
			t.Fatal(err)
		}
	}
	const data = `{"View":{"id":"legacy","name":"Banco","engine":"mysql","host":"old.example.test","port":15100,
		"publication":"verified","credentialsPending":true},"Desired":"running","Action":"domain"}`
	for _, statement := range []string{
		"INSERT INTO hosted_databases VALUES('legacy','owner','mysql',15100,'old.example.test','" + data + "',NULL)",
		"INSERT INTO hosted_database_metrics VALUES ('legacy',1,'{}')",
	} {
		if _, err = db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	legacyKey := make([]byte, 32)
	box, err := newSecretBox(legacyKey)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, box.NonceSize())
	const legacyPlaintext = `{"Admin":"legacy-admin","Password":"legacy-password","Reveal":false}`
	legacySecret := box.Seal(nonce, nonce, []byte(legacyPlaintext), []byte("legacy"))
	if _, err = db.Exec("UPDATE hosted_databases SET secret=? WHERE id='legacy'", legacySecret); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := persistence.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.EnvironmentVault = testVault{"hosted-database-master": base64.StdEncoding.EncodeToString(legacyKey)}
	m := New(store, "test-installation-key")
	r, err := m.get("owner", "legacy")
	if err != nil || r.Host != localHost || r.Port != 0 || r.ReservedPort != 0 || r.Action != "" || r.CredentialsPending || r.Desired != "running" {
		t.Fatalf("registro migrado: %+v (%v)", r, err)
	}
	credentials, err := m.secrets(r)
	if err != nil || credentials.Admin != "legacy-admin" || credentials.Password != "legacy-password" || credentials.Reveal {
		t.Fatal("credenciais não foram preservadas", err)
	}
	store.EnvironmentVault = testVault{}
	m = New(store, "test-installation-key")
	credentials, err = m.secrets(r)
	if err != nil || credentials.Password != "legacy-password" || credentials.Reveal {
		t.Fatal("credenciais migradas indisponíveis", err)
	}
	for _, expected := range []int{1, 0} {
		var count int
		if err = store.DB.QueryRow("SELECT count(*) FROM hosted_database_metrics").Scan(&count); err != nil || count != expected {
			t.Fatalf("métricas: %d, esperado %d (%v)", count, expected, err)
		}
		if _, err = store.DB.Exec("DELETE FROM hosted_databases WHERE id='legacy'"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDockerDatabases(t *testing.T) {
	if os.Getenv("CLOUDFORGE_TEST_DATABASES") != "1" {
		t.Skip("defina CLOUDFORGE_TEST_DATABASES=1 para executar com Docker Linux")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	if !(docker{}).available(ctx) {
		t.Fatal("Docker Linux indisponível")
	}
	for _, engine := range []string{"postgresql", "mysql", "mongodb", "redis"} {
		t.Run(engine, func(t *testing.T) {
			t.Parallel()
			m := testManager(t)
			i, err := m.Create(ctx, "test", Input{Name: "Integration " + engine, Engine: engine})
			if err != nil {
				t.Fatal(err)
			}
			r, err := m.get("test", i.ID)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				clean, stop := context.WithTimeout(context.Background(), time.Minute)
				defer stop()
				if err := m.docker.remove(clean, r); err != nil {
					t.Error(err)
				}
			})
			apply := func(label string) {
				t.Helper()
				if err := m.reconcile(ctx, &r); err != nil {
					out, _ := m.docker.command(ctx, nil, "ps", "-a", "--filter", "name="+containerName(r), "--format", "{{.Status}}")
					t.Fatalf("%s: %v (%s)", label, err, strings.TrimSpace(string(out)))
				}
			}
			apply("create")
			if r.State != "running" || r.Port == 0 || !r.CredentialsPending {
				t.Fatalf("estado inicial: %v", r.State)
			}
			original, err := m.secrets(r)
			if err != nil {
				t.Fatal(err)
			}
			tunnelPort, stopTunnel, err := m.OpenDatabaseTunnel(r.Owner, r.ID)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(stopTunnel)
			probe, err := dialTLS(ctx, r, original.TLS, tunnelPort)
			if err != nil {
				t.Fatalf("TLS pela origem privada do túnel: %v", err)
			}
			_ = probe.Close()
			stopTunnel()
			if len(m.lanHosts[r.ID]) != 0 {
				ports, databases, err := m.databaseLANInstances()
				if err != nil {
					t.Fatal(err)
				}
				relays := make(map[string]databaseLANRelay)
				m.firewallPorts = ports
				m.reconcileDatabaseLANRelays(ctx, databases, ports, relays)
				for _, relay := range relays {
					relay.stop()
				}
				if len(m.view(r).LANHosts) == 0 {
					t.Fatal("a escuta de rede não validou nenhum IPv4 com TLS")
				}
			}
			operate := func(action string) {
				t.Helper()
				if _, err := m.Change("test", r.ID, Change{Action: action, Confirmation: r.Name}); err != nil {
					t.Fatal(err)
				}
				r, err = m.get("test", r.ID)
				if err != nil {
					t.Fatal(err)
				}
				apply(action)
			}
			runData := func(write bool) {
				t.Helper()
				shell, err := persistenceProbe(r.Engine, write)
				if err != nil {
					t.Fatal(err)
				}
				current, err := m.secrets(r)
				if err != nil {
					t.Fatal(err)
				}
				out, err := m.docker.run(ctx, r, "/bin/sh", strings.NewReader(current.Password+"\n"), "-ec", shell)
				if err != nil || (!write && !strings.Contains(string(out), "preserved")) {
					t.Fatalf("persistência: %v", err)
				}
			}
			runData(true)
			port := r.Port
			// Simulate upgrading a running TLS instance from a release that
			// has not issued any client material.
			old := original
			oldMaterial := *original.TLS
			oldMaterial.Client = nil
			old.TLS = &oldMaterial
			if err = m.saveSecrets(r, old); err != nil {
				t.Fatal(err)
			}
			if engine == "redis" {
				const disableClientTLS = `IFS= read -r REDISCLI_AUTH
export REDISCLI_AUTH
exec redis-cli --tls --cacert /run/cloudforge/ca.crt -h 127.0.0.1 -p 6379 --user cfadmin -e CONFIG SET tls-auth-clients no`
				if _, err = m.docker.run(ctx, r, "/bin/sh", strings.NewReader(old.Admin+"\n"), "-ec", disableClientTLS); err != nil {
					t.Fatal(err)
				}
			}
			started := *r.StartedAt
			delete(m.ready, r.ID) // Core has restarted; Docker has not.
			apply("backfill de cliente")
			original, err = m.secrets(r)
			if err != nil || !started.Equal(*r.StartedAt) || original.Password != old.Password || original.Admin != old.Admin ||
				!bytes.Equal(original.TLS.PEM, old.TLS.PEM) || !bytes.Equal(original.TLS.Key, old.TLS.Key) || !bytes.Equal(original.TLS.CA, old.TLS.CA) {
				t.Fatal("backfill alterou o container, as credenciais ou o TLS do servidor", err)
			}
			runData(false)
			before, _, err := m.Certificate("test", i.ID, "pem")
			if err != nil {
				t.Fatal(err)
			}
			operate("certificate")
			after, _, err := m.Certificate("test", i.ID, "pem")
			if err != nil || bytes.Equal(before, after) || r.Port != port {
				t.Fatal("o certificado ativo não foi redefinido na mesma porta", err)
			}
			newTLS, err := m.secrets(r)
			if err != nil || newTLS.Admin != original.Admin || newTLS.Password != original.Password || !bytes.Equal(newTLS.TLS.CA, original.TLS.CA) {
				t.Fatal("a redefinição não preservou a CA ou a senha", err)
			}
			key, _, err := m.Certificate("test", i.ID, "key")
			if err != nil || bytes.Equal(key, original.TLS.Client.Key) || !bytes.Equal(key, newTLS.TLS.Client.Key) {
				t.Fatal("a redefinição não atualizou a chave de cliente para download", err)
			}
			runData(false)
			if r.Engine == "redis" {
				// The new certificate may already be serving when the final
				// commit fails. The previous certificate must be served again.
				if _, err = m.db.Exec(`CREATE TRIGGER reject_rotation BEFORE UPDATE OF secret ON hosted_databases
					BEGIN SELECT RAISE(ABORT, 'test rotation persistence failure'); END;`); err != nil {
					t.Fatal(err)
				}
				operate("certificate")
				if _, err = m.db.Exec("DROP TRIGGER reject_rotation"); err != nil {
					t.Fatal(err)
				}
				restored, _, err := m.Certificate("test", i.ID, "pem")
				if err != nil || !bytes.Equal(restored, after) || r.Issue == "" {
					t.Fatal("não restaurou e revalidou o certificado ativo", err)
				}
				runData(false)
			}
			operate("stop")
			operate("start")
			restarted, _, err := m.Certificate("test", i.ID, "pem")
			if err != nil || !bytes.Equal(restarted, after) {
				t.Fatal("o certificado não sobreviveu ao reinício", err)
			}
			runData(false)
			operate("restart")
			if r.Port != port {
				t.Fatal("a porta mudou")
			}
			runData(false)
			// Simulate a legacy container still holding the existing data volume.
			if r.Engine == "mysql" {
				const requireTLS = `IFS= read -r admin
export MYSQL_PWD="$admin"
exec mysql --protocol=SOCKET -u root -e "ALTER USER 'cloudforge'@'%' REQUIRE SSL;"`
				if _, err = m.docker.run(ctx, r, "/bin/sh", strings.NewReader(original.Admin+"\n"), "-ec", requireTLS); err != nil {
					t.Fatal(err)
				}
			}
			operate("stop")
			if err = m.docker.lifecycle(ctx, r, "rm"); err != nil {
				t.Fatal(err)
			}
			name := containerName(r)
			cfg := engines[r.Engine]
			legacyBind := localHost
			if engine == "postgresql" {
				legacyBind = "0.0.0.0"
			}
			args := []string{"create", "--pull", "never", "--name", name,
				"--label", "cloudforge.database=" + r.ID, "--label", "cloudforge.database.local=1", "--network", name,
				"--publish", fmt.Sprintf("%s:%d:%d", legacyBind, port, cfg.Port),
				"--mount", "type=volume,source=" + name + ",target=" + cfg.Data}
			if engine == "postgresql" {
				// The old host binding alone must trigger migration of a TLS container.
				args = append(args, "--label", "cloudforge.database.tls=1")
			}
			args = append(args, "--entrypoint", "/bin/sh", cfg.Image, "-c", "sleep 600")
			if _, err = m.docker.command(ctx, nil, args...); err != nil {
				t.Fatal(err)
			}
			operate("start")
			runData(false)
			if r.Port != port {
				t.Fatal("a migração alterou a porta publicada")
			}
			if r.Engine == "mysql" {
				const localLogin = `IFS= read -r password
export MYSQL_PWD="$password"
exec mysql --protocol=TCP -h 127.0.0.1 -u cloudforge --ssl-mode=DISABLED --get-server-public-key -Ns cloudforge -e 'SELECT 1'`
				if _, err := m.docker.run(ctx, r, "/bin/sh", strings.NewReader(original.Password+"\n"), "-ec", localLogin); err == nil {
					t.Fatal("MySQL aceitou uma conexão sem TLS")
				}
			}
			if _, exists, err := m.docker.inspectNamed(ctx, r, name+"-legacy"); err != nil || exists {
				t.Fatal("container legado não foi removido", err)
			}
			operate("password")
			rotated, err := m.secrets(r)
			if err != nil || original.Password == rotated.Password {
				t.Fatal("senha não alterada", err)
			}
			runData(false)
			runtime, _, err := m.docker.inspect(ctx, r)
			if err != nil || runtime.LocalPort != port || !runtime.Local {
				t.Fatal("container indisponível", err)
			}
			if _, err = m.docker.metrics(ctx, r, true); err != nil {
				t.Fatal(err)
			}
			operate("delete")
			if _, err = m.get("test", i.ID); !errors.Is(err, ErrNotFound) {
				t.Fatal("registro permaneceu", err)
			}
			if _, exists, err := m.docker.inspect(ctx, r); err != nil || exists {
				t.Fatal("container permaneceu", err)
			}
		})
	}
}

func TestLANFirewallQueuesOnlyExplicitApproval(t *testing.T) {
	m := testManager(t)
	if err := m.RequestLANFirewall(); !errors.Is(err, ErrConflict) {
		t.Fatalf("a alteração sem configuração pendente deveria ser recusada: %v", err)
	}
	m.firewallStatus, m.firewallTarget = "consent", []int{52345, 52346}
	if len(m.firewallApproval) != 0 {
		t.Fatal("verificar a configuração não deveria solicitar elevação")
	}
	if err := m.RequestLANFirewall(); err != nil {
		t.Fatal(err)
	}
	m.firewallTarget[0] = 52347
	if got := <-m.firewallApproval; !slices.Equal(got, []int{52345, 52346}) {
		t.Fatalf("a aprovação mudou depois de enfileirada: %v", got)
	}
	if err := m.RequestLANFirewall(); !errors.Is(err, ErrConflict) {
		t.Fatalf("a autorização pendente não deveria ser lançada duas vezes: %v", err)
	}
}

func persistenceProbe(engine string, write bool) (string, error) {
	var query, read, command string
	switch engine {
	case "postgresql":
		query, read = "CREATE TABLE records (value text); INSERT INTO records VALUES ('preserved');", "SELECT value FROM records;"
		command = `PGPASSWORD="$password" PGSSLMODE=verify-full PGSSLROOTCERT=/run/cloudforge/ca.crt psql -XtA -h 127.0.0.1 -U cloudforge -d cloudforge -v ON_ERROR_STOP=1 -c "%s"`
	case "mysql":
		query, read = "CREATE TABLE records (value varchar(20)); INSERT INTO records VALUES ('preserved');", "SELECT value FROM records;"
		command = `MYSQL_PWD="$password" mysql --protocol=TCP --ssl-mode=VERIFY_IDENTITY --ssl-ca=/run/cloudforge/ca.crt -h localhost -u cloudforge -Ns cloudforge -e "%s"`
	case "mongodb":
		query, read = "db.records.insertOne({value:'preserved'})", "print(db.records.findOne().value)"
		command = `mongosh --quiet --tls --tlsCAFile /run/cloudforge/ca.crt --host 127.0.0.1 --username cloudforge --password "$password" --authenticationDatabase cloudforge --eval "%s" cloudforge`
	case "redis":
		query, read = "SET records preserved", "GET records"
		command = `REDISCLI_AUTH="$password" redis-cli --tls --cacert /run/cloudforge/ca.crt -h 127.0.0.1 --user cloudforge -e %s`
	default:
		return "", errors.New("tecnologia desconhecida")
	}
	if !write {
		query = read
	}
	return "IFS= read -r password\n" + fmt.Sprintf(command, query), nil
}

func TestDialDatabaseTunnelCacheAndNonBlockingDial(t *testing.T) {
	m := testManager(t)
	ctx := context.Background()
	inst, err := m.Create(ctx, "owner", Input{Name: "TunnelCache", Engine: "redis"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := m.get("owner", inst.ID)
	if err != nil {
		t.Fatal(err)
	}
	material, err := m.issueTLS(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.saveSecrets(r, secret{Admin: "admin", Password: "pass", TLS: material}); err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(material.PEM, material.Key)
	if err != nil {
		t.Fatal(err)
	}
	var tlsProbes atomic.Int32
	listener, err := tls.Listen("tcp4", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{pair},
		MinVersion:   tls.VersionTLS12,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			tlsProbes.Add(1)
			_ = conn.(*tls.Conn).Handshake()
			_ = conn.Close()
		}
	}()

	port := listener.Addr().(*net.TCPAddr).Port
	r.State, r.Action, r.TLSValidated = "running", "", true
	r.Port, r.ReservedPort = port, port
	if err := m.save(r); err != nil {
		t.Fatal(err)
	}
	if err := m.setPort(&r, port); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.ready[r.ID] = "stamp-1"
	m.mu.Unlock()

	var dialCalls atomic.Int32
	var failDial atomic.Bool
	dialBlocked := make(chan struct{}, 1)
	releaseDial := make(chan struct{})
	var blockOnce sync.Once
	m.dialTunnel = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialCalls.Add(1)
		if failDial.Load() {
			return nil, errors.New("dial failed")
		}
		blockOnce.Do(func() {
			dialBlocked <- struct{}{}
			<-releaseDial
		})
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}

	// First dial (cache miss) must perform TLS probe, then release m.mu before calling dialTunnel.
	done := make(chan error, 1)
	go func() {
		conn, err := m.dialDatabaseTunnel(ctx, "owner", r.ID)
		if conn != nil {
			_ = conn.Close()
		}
		done <- err
	}()
	<-dialBlocked
	// If m.mu were held during dialTunnel, List would deadlock.
	listDone := make(chan error, 1)
	go func() {
		_, err := m.List(ctx, "owner")
		listDone <- err
	}()
	select {
	case err := <-listDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		close(releaseDial)
		t.Fatal("m.mu was held during dialDatabaseTunnel DialContext")
	}
	close(releaseDial)
	if err := <-done; err != nil {
		t.Fatalf("first dial failed: %v", err)
	}
	if tlsProbes.Load() != 1 || dialCalls.Load() != 1 {
		t.Fatalf("unexpected counts after miss: probes=%d dials=%d", tlsProbes.Load(), dialCalls.Load())
	}

	// Second dial (cache hit) must skip TLS probe and SQLite reads.
	conn, err := m.dialDatabaseTunnel(ctx, "owner", r.ID)
	if err != nil {
		t.Fatalf("cached dial failed: %v", err)
	}
	_ = conn.Close()
	if tlsProbes.Load() != 1 || dialCalls.Load() != 2 {
		t.Fatalf("cache hit should skip TLS probe: probes=%d dials=%d", tlsProbes.Load(), dialCalls.Load())
	}

	// Dial error must invalidate cache entry so next dial re-probes TLS.
	failDial.Store(true)
	if _, err := m.dialDatabaseTunnel(ctx, "owner", r.ID); err == nil {
		t.Fatal("expected dial error")
	}
	failDial.Store(false)
	conn, err = m.dialDatabaseTunnel(ctx, "owner", r.ID)
	if err != nil {
		t.Fatalf("dial after error invalidation failed: %v", err)
	}
	_ = conn.Close()
	if tlsProbes.Load() != 2 || dialCalls.Load() != 4 {
		t.Fatalf("expected re-probe after dial error: probes=%d dials=%d", tlsProbes.Load(), dialCalls.Load())
	}

	// Stamp change in m.ready must invalidate cache.
	m.mu.Lock()
	m.ready[r.ID] = "stamp-2"
	m.mu.Unlock()
	conn, err = m.dialDatabaseTunnel(ctx, "owner", r.ID)
	if err != nil {
		t.Fatalf("dial after stamp change failed: %v", err)
	}
	_ = conn.Close()
	if tlsProbes.Load() != 3 {
		t.Fatalf("expected re-probe after stamp change, got %d", tlsProbes.Load())
	}
}

func TestCollectMetricsStorageThrottle(t *testing.T) {
	m := testManager(t)
	r := record{Instance: Instance{ID: "db-storage-throttle", Engine: "postgresql"}}
	var measureCalls, totalCalls atomic.Int32
	var reported uint64 = 4096
	collector := func(_ context.Context, _ record, measureStorage bool) (Metric, error) {
		totalCalls.Add(1)
		sample := Metric{Time: time.Now().UnixMilli(), CPU: 1.5}
		if measureStorage {
			measureCalls.Add(1)
			v := reported
			sample.Storage = &v
		}
		return sample, nil
	}

	// Tick 1: measures storage.
	s1, err := m.collectMetrics(context.Background(), r, collector)
	if err != nil || s1.Storage == nil || *s1.Storage != 4096 {
		t.Fatalf("tick 1: %+v (%v)", s1, err)
	}
	// Tick 2: within 5 minutes -> skips storage measurement and reuses cached bytes.
	s2, err := m.collectMetrics(context.Background(), r, collector)
	if err != nil || s2.Storage == nil || *s2.Storage != 4096 {
		t.Fatalf("tick 2: %+v (%v)", s2, err)
	}
	if measureCalls.Load() != 1 || totalCalls.Load() != 2 {
		t.Fatalf("expected 1 storage measurement across 2 ticks, got measure=%d total=%d", measureCalls.Load(), totalCalls.Load())
	}

	// Simulate 5+ minutes elapsed -> next tick measures storage again.
	m.mu.Lock()
	entry := m.lastStorage[r.ID]
	entry.at = time.Now().Add(-6 * time.Minute)
	m.lastStorage[r.ID] = entry
	m.mu.Unlock()
	reported = 8192

	s3, err := m.collectMetrics(context.Background(), r, collector)
	if err != nil || s3.Storage == nil || *s3.Storage != 8192 {
		t.Fatalf("tick 3: %+v (%v)", s3, err)
	}
	if measureCalls.Load() != 2 || totalCalls.Load() != 3 {
		t.Fatalf("expected 2 storage measurements across 3 ticks, got measure=%d total=%d", measureCalls.Load(), totalCalls.Load())
	}
}

func TestSaveIfChangedLockedDirtyCheck(t *testing.T) {
	m := testManager(t)
	inst, err := m.Create(context.Background(), "owner", Input{Name: "DirtyCheck", Engine: "postgresql"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := m.get("owner", inst.ID)
	if err != nil {
		t.Fatal(err)
	}

	m.mu.Lock()
	err = m.saveIfChangedLocked(r)
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	if _, err := m.db.Exec(`CREATE TRIGGER deny_unchanged_db_update BEFORE UPDATE OF data ON hosted_databases
		BEGIN SELECT RAISE(ABORT, 'unexpected database write'); END;`); err != nil {
		t.Fatal(err)
	}

	// Unchanged record (and transient view-only fields) must skip SQLite UPDATE.
	r.LANHosts = []string{"192.168.1.10"}
	r.Latest = &Metric{CPU: 10}
	m.mu.Lock()
	err = m.saveIfChangedLocked(r)
	m.mu.Unlock()
	if err != nil {
		t.Fatalf("unchanged record triggered SQLite write: %v", err)
	}

	// Dirty record must attempt SQLite UPDATE.
	r.Name = "DirtyCheckUpdated"
	m.mu.Lock()
	err = m.saveIfChangedLocked(r)
	m.mu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "unexpected database write") {
		t.Fatalf("dirty record did not execute SQLite write: %v", err)
	}

	if _, err := m.db.Exec("DROP TRIGGER deny_unchanged_db_update"); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	err = m.saveIfChangedLocked(r)
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
}
