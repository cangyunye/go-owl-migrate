package service

import (
	"strings"
	"testing"

	"github.com/cangyunye/go-owl-migrate/internal/dialect"
	md "github.com/cangyunye/go-owl-migrate/internal/metadata"
	"github.com/cangyunye/go-owl-migrate/internal/registry"
)

func serialTable() *md.TableDef {
	tbl := &md.TableDef{
		TableSchema: "public",
		TableName:   "T",
		Columns: []*md.ColumnDef{
			{TableSchema: "public", TableName: "T", ColumnName: "id", OrdinalPosition: 1,
				DataType: "integer", Nullable: "NO",
				DefaultValue: "nextval('t_id_seq'::regclass)", IsIdentity: "NO"},
			{TableSchema: "public", TableName: "T", ColumnName: "name", OrdinalPosition: 2,
				DataType: "character varying", DataLength: 50, Nullable: "YES", IsIdentity: "NO"},
		},
	}
	tbl.AddPrimaryKey("t_pkey", "id")
	return tbl
}

func TestPostgresSerialPKBecomesMySQLAutoIncrement(t *testing.T) {
	pg, err := registry.Get("postgres")
	if err != nil {
		t.Fatal(err)
	}
	my, err := registry.Get("mysql")
	if err != nil {
		t.Fatal(err)
	}
	converted := ConvertTableTypes(serialTable(), pg, my, dialect.BuildOptions{TargetDialect: "mysql"})
	if !converted.Columns[0].IsIdentityColumn() {
		t.Fatal("serial primary key should be marked as auto-increment for MySQL")
	}
	if converted.Columns[0].DefaultValue != "" {
		t.Errorf("nextval default should be dropped, got %q", converted.Columns[0].DefaultValue)
	}
	if converted.Columns[1].IsIdentityColumn() {
		t.Error("non-serial column must not be auto-increment")
	}
	ddl, err := my.BuildCreateTable(converted, dialect.BuildOptions{TargetDialect: "mysql"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ddl, "AUTO_INCREMENT") {
		t.Errorf("DDL missing AUTO_INCREMENT:\n%s", ddl)
	}
	if !strings.Contains(ddl, "PRIMARY KEY (`id`)") {
		t.Errorf("DDL missing inline PRIMARY KEY:\n%s", ddl)
	}
}

func TestPostgresSerialWithoutSingleColumnPKIsNotAutoIncrement(t *testing.T) {
	pg, _ := registry.Get("postgres")
	my, _ := registry.Get("mysql")
	opts := dialect.BuildOptions{TargetDialect: "mysql"}

	noPK := serialTable()
	noPK.PrimaryKeys = nil
	if ConvertTableTypes(noPK, pg, my, opts).Columns[0].IsIdentityColumn() {
		t.Error("serial without a primary key must not become AUTO_INCREMENT")
	}

	composite := serialTable()
	composite.AddPrimaryKey("t_pkey", "name")
	if ConvertTableTypes(composite, pg, my, opts).Columns[0].IsIdentityColumn() {
		t.Error("serial in a composite primary key must not become AUTO_INCREMENT")
	}
}

func TestPostgresSerialStaysPlainForPostgresTarget(t *testing.T) {
	pg, _ := registry.Get("postgres")
	converted := ConvertTableTypes(serialTable(), pg, pg, dialect.BuildOptions{TargetDialect: "postgres"})
	if converted.Columns[0].IsIdentityColumn() {
		t.Error("serial must not be rewritten when the target is PostgreSQL")
	}
}

// MySQL primary keys can arrive as PrimaryKeys (PostgreSQL/Oracle metadata)
// instead of an index literally named PRIMARY. The DDL must still carry the
// inline PRIMARY KEY, otherwise AUTO_INCREMENT is invalid.
func TestMySQLDDLEmitsPrimaryKeyFromPrimaryKeys(t *testing.T) {
	my, _ := registry.Get("mysql")
	tbl := &md.TableDef{
		TableSchema: "public", TableName: "T",
		Columns: []*md.ColumnDef{
			{TableSchema: "public", TableName: "T", ColumnName: "id", OrdinalPosition: 1, DataType: "integer", Nullable: "NO"},
			{TableSchema: "public", TableName: "T", ColumnName: "name", OrdinalPosition: 2, DataType: "character varying", DataLength: 50, Nullable: "YES"},
		},
	}
	tbl.AddPrimaryKey("t_pkey", "id")
	ddl, err := my.BuildCreateTable(tbl, dialect.BuildOptions{TargetDialect: "mysql"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ddl, "PRIMARY KEY (`id`)") {
		t.Errorf("DDL missing PRIMARY KEY from PrimaryKeys:\n%s", ddl)
	}
}
