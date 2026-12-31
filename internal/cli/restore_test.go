package cli

import (
	"strings"
	"testing"
)

func TestMergeEnv(t *testing.T) {
	old := "DB_EMBEDDED=true\nDB_PASSWORD=old\n\nJWT_SECRET=a=b\nSECRETS_KEY='q'\nPUBLIC_URL=https://hub.example.com\n"
	current := "DB_EMBEDDED=true\nDB_PASSWORD=p@ss/word\nJWT_SECRET=new\nPUBLIC_URL=http://1.2.3.4\n"
	got := mergeEnv(old, current)
	want := "JWT_SECRET=a=b\nSECRETS_KEY='q'\nPUBLIC_URL=https://hub.example.com\nDB_EMBEDDED=true\nDB_PASSWORD=p@ss/word\n"
	if got != want {
		t.Fatalf("got\n%s", got)
	}
	if dsn := databaseURL(got); dsn != "postgres://asdl:p%40ss%2Fword@127.0.0.1:54329/asdl_hub?sslmode=disable" {
		t.Error(dsn)
	}
	if domainOf(got) != "hub.example.com" || portOf(got) != "8080" || !strings.HasSuffix(databaseURL("DB_HOST=db\n"), "@db:5432/asdl_hub?sslmode=disable") {
		t.Error("wrong address")
	}
}
