package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestHostEnrolment(t *testing.T) {
	ctx := context.Background()
	s, _ := open(t)
	clock := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }
	issued := 0
	issue := func(serial string) func() (string, time.Time, error) {
		return func() (string, time.Time, error) { issued++; return serial, clock.Add(30 * 24 * time.Hour), nil }
	}
	if _, err := s.AddEnrolment(ctx, "backup-01", "tok-1", "user:ada", "api"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.HostCertCurrent(ctx, "backup-01", ""); ok {
		t.Fatal("an unenrolled host's empty serial is current")
	}
	// another host's token, an unknown one: refused, and nothing is issued
	for name, c := range map[string][2]string{"another host": {"model-host", "tok-1"}, "an unknown token": {"backup-01", "tok-x"}} {
		if err := s.Enrol(ctx, c[0], c[1], issue("s0")); !errors.Is(err, ErrEnrolment) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// a failed issue does not spend the token
	if err := s.Enrol(ctx, "backup-01", "tok-1", func() (string, time.Time, error) { return "", time.Time{}, errors.New("bad request") }); err == nil {
		t.Fatal("a failed issue enrolled")
	}
	if err := s.Enrol(ctx, "backup-01", "tok-1", issue("s1")); err != nil {
		t.Fatal(err)
	}
	if issued != 1 {
		t.Fatalf("issued %d times", issued)
	}
	if err := s.Enrol(ctx, "backup-01", "tok-1", issue("s2")); !errors.Is(err, ErrEnrolment) || issued != 1 {
		t.Fatalf("a token used twice: %v, issued %d", err, issued)
	}
	if ok, _ := s.HostCertCurrent(ctx, "backup-01", "s1"); !ok {
		t.Fatal("the enrolled certificate is not current")
	}
	// a late token
	if _, err := s.AddEnrolment(ctx, "backup-01", "tok-2", "user:ada", "api"); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(EnrolmentValidity)
	if err := s.Enrol(ctx, "backup-01", "tok-2", issue("s2")); !errors.Is(err, ErrEnrolment) || issued != 1 {
		t.Fatalf("a token at its expiry: %v", err)
	}
	clock = clock.Add(-time.Second)
	if err := s.Enrol(ctx, "backup-01", "tok-2", issue("s2")); err != nil {
		t.Fatalf("a token a second before its expiry: %v", err)
	}
	// re-enrolment replaces the certificate: only the newest is current
	if ok, _ := s.HostCertCurrent(ctx, "backup-01", "s1"); ok {
		t.Fatal("the replaced certificate is still current")
	}
	if ok, _ := s.HostCertCurrent(ctx, "backup-01", "s2"); !ok {
		t.Fatal("the new certificate is not current")
	}
	// revoke: the certificate and any unused token stop working; a new token brings the host back
	if _, err := s.AddEnrolment(ctx, "backup-01", "tok-3", "user:ada", "api"); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeHost(ctx, "backup-01", "user:ada", "api"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.HostCertCurrent(ctx, "backup-01", "s2"); ok {
		t.Fatal("a revoked host's certificate is current")
	}
	if err := s.Enrol(ctx, "backup-01", "tok-3", issue("s3")); !errors.Is(err, ErrEnrolment) {
		t.Fatalf("a token minted before the revocation: %v", err)
	}
	if err := s.RevokeHost(ctx, "model-host", "user:ada", "api"); !errors.Is(err, ErrNoSuchHost) {
		t.Fatalf("revoking an unknown host: %v", err)
	}
	if _, err := s.AddEnrolment(ctx, "backup-01", "tok-4", "user:ada", "api"); err != nil {
		t.Fatal(err)
	}
	if err := s.Enrol(ctx, "backup-01", "tok-4", issue("s4")); err != nil {
		t.Fatal(err)
	}
	hs, err := s.Hosts(ctx)
	if err != nil || len(hs) != 1 || hs[0].CertSHA256 != "s4" || hs[0].RevokedAt != nil || hs[0].EnrolledAt == nil {
		t.Fatalf("hosts: %+v %v", hs, err)
	}
	var kinds []string
	rows, _ := s.db.Query(`SELECT kind FROM events WHERE subject = 'host:backup-01' ORDER BY seq`)
	for rows.Next() {
		var k string
		rows.Scan(&k)
		kinds = append(kinds, k)
	}
	rows.Close()
	want := "host.enrolment host.enrolled host.enrolment host.enrolled host.enrolment host.revoked host.enrolment host.enrolled"
	if got := join(kinds); got != want {
		t.Fatalf("events:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenewHost(t *testing.T) {
	ctx := context.Background()
	s, _ := open(t)
	if _, err := s.AddEnrolment(ctx, "backup-01", "tok", "user:ada", "api"); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(30 * 24 * time.Hour)
	if err := s.Enrol(ctx, "backup-01", "tok", func() (string, time.Time, error) { return "s1", until, nil }); err != nil {
		t.Fatal(err)
	}
	if err := s.RenewHost(ctx, "backup-01", "s0", "s2", until); !errors.Is(err, ErrNotCurrent) {
		t.Fatalf("a renewal from a replaced certificate: %v", err)
	}
	if err := s.RenewHost(ctx, "backup-01", "s1", "s2", until); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.HostCertCurrent(ctx, "backup-01", "s2"); !ok {
		t.Fatal("the renewed certificate is not current")
	}
	if err := s.RenewHost(ctx, "backup-01", "s1", "s3", until); !errors.Is(err, ErrNotCurrent) {
		t.Fatalf("a second renewal from the old certificate: %v", err)
	}
	if err := s.RevokeHost(ctx, "backup-01", "user:ada", "api"); err != nil {
		t.Fatal(err)
	}
	if err := s.RenewHost(ctx, "backup-01", "", "s4", until); !errors.Is(err, ErrNotCurrent) {
		t.Fatalf("a revoked host renewing: %v", err)
	}
}

// RFC-0018 §10: when a host's last read ended, whatever started it; a read in flight, never sent, or a write says nothing.
func TestLastHostRead(t *testing.T) {
	ctx := context.Background()
	s, _ := open(t)
	clock := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }
	if _, ok, err := s.LastHostRead(ctx, "web1"); err != nil || ok {
		t.Fatalf("no read yet: %v %v", ok, err)
	}
	start := func(id string, by time.Duration) {
		clock = clock.Add(by)
		if err := s.StartHostProbe(ctx, HostExecution{ID: id, Host: "web1", Action: "host.uptime", Envelope: []byte("x")}); err != nil {
			t.Fatal(err)
		}
	}
	start("read-1", 0)
	if _, ok, _ := s.LastHostRead(ctx, "web1"); ok {
		t.Fatal("a read still in flight counted")
	}
	s.EndHostExecution(ctx, "read-1", ExecNotSent, 0, "", "not connected", "")
	if _, ok, _ := s.LastHostRead(ctx, "web1"); ok {
		t.Fatal("a read never sent counted")
	}
	start("read-2", time.Minute)
	s.EndHostExecution(ctx, "read-2", "denied", 0, "", "read_ceiling is off", "")
	start("probe-1", time.Hour)
	s.EndHostExecution(ctx, "probe-1", "done", 0, "", "", "")
	at, ok, err := s.LastHostRead(ctx, "web1")
	if err != nil || !ok || !at.Equal(clock) {
		t.Fatalf("the newest ended read is the probe's: %v %v %v", at, ok, err)
	}
	if _, ok, _ := s.LastHostRead(ctx, "web2"); ok {
		t.Fatal("another host's read counted")
	}
}
