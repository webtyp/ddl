package ddl

import (
	"webtyp.com/fmt"
	"webtyp.com/model"
	"webtyp.com/storage"
)

// RenameProvider is implemented by generated models when db:"old_name=X" tags are present.
type RenameProvider interface {
	OldNames() map[string]string
}

// SyncSchema reconciles one table to the given fields, with no model instance.
func (d *DB) SyncSchema(table string, fields []model.Field) error {
	m := &schemaModel{name: table, fields: fields}
	return d.Sync(m)
}

type schemaModel struct {
	name   string
	fields []model.Field
}

func (s *schemaModel) ModelName() string              { return s.name }
func (s *schemaModel) Schema() []model.Field          { return s.fields }
func (s *schemaModel) Pointers() []any                { return nil }
func (s *schemaModel) IsNil() bool                    { return s == nil }
func (s *schemaModel) EncodeFields(model.FieldWriter) {}
func (s *schemaModel) DecodeFields(model.FieldReader) {}

// Sync reconciles the database to match the given models.
func (d *DB) Sync(models ...model.Model) error {
	if len(models) == 0 {
		return nil
	}
	txExec, ok := d.conn.(storage.TxExecutor)
	dmlCompiler, hasCompiler := d.conn.(storage.Compiler)
	if !ok || !hasCompiler {
		return d.syncAll(models...)
	}
	bound, err := txExec.BeginTx()
	if err != nil {
		return err
	}
	// boundConn re-pairs the transaction-bound Executor with the original connection's
	// Compiler (compiling doesn't depend on being inside a transaction, only executing
	// does) — same pattern orm.DB.Tx uses for the exact same reason, see
	// https://github.com/webtyp/orm/blob/main/docs/PLAN.md §4.3. ddl doesn't import orm,
	// so this is a small independent copy of the same idea, not a shared type.
	var conn storage.Conn = boundConn{TxBoundExecutor: bound, Compiler: dmlCompiler}
	// The columns are read through the transaction, so a column this Sync just created or renamed is seen.
	// A connection whose transaction cannot list them must route its own queries into it.
	intro, hasIntro := bound.(TableIntrospector)
	if !hasIntro {
		intro, hasIntro = d.conn.(TableIntrospector)
	}
	inspect, hasInspect := bound.(SchemaInspector)
	if !hasInspect {
		inspect, hasInspect = d.conn.(SchemaInspector)
	}
	if hasIntro && hasInspect {
		conn = boundConnWithBoth{
			boundConn:         boundConn{TxBoundExecutor: bound, Compiler: dmlCompiler},
			TableIntrospector: intro,
			SchemaInspector:   inspect,
		}
	} else if hasIntro {
		conn = boundConnWithIntrospector{
			boundConn:         boundConn{TxBoundExecutor: bound, Compiler: dmlCompiler},
			TableIntrospector: intro,
		}
	} else if hasInspect {
		conn = boundConnWithSchema{
			boundConn:       boundConn{TxBoundExecutor: bound, Compiler: dmlCompiler},
			SchemaInspector: inspect,
		}
	}

	txDB := &DB{conn: conn, ddlCompiler: d.ddlCompiler, log: d.log}
	if err := txDB.syncAll(models...); err != nil {
		bound.Rollback()
		return err
	}
	return bound.Commit()
}

// boundConn satisfies storage.Conn by composing a transaction-bound Executor with the original
// connection's Compiler half.
type boundConn struct {
	storage.TxBoundExecutor
	storage.Compiler
}

type boundConnWithIntrospector struct {
	boundConn
	TableIntrospector
}

type boundConnWithSchema struct {
	boundConn
	SchemaInspector
}

type boundConnWithBoth struct {
	boundConn
	TableIntrospector
	SchemaInspector
}

func (d *DB) syncAll(models ...model.Model) error {
	for _, m := range models {
		if err := d.syncModel(m); err != nil {
			return err
		}
	}
	return nil
}

func (d *DB) syncModel(m model.Model) error {
	tableName := m.ModelName()
	schema := withTextSearchColumn(m.Schema())

	// 1. Emit OpCreateTable (idempotent)
	if err := d.createTable(m); err != nil {
		return wrapSyncErr(err)
	}

	// 2. Cast conn to TableIntrospector
	introspector, ok := d.conn.(TableIntrospector)
	if !ok {
		// Fallback to purely additive loop
		for _, field := range schema {
			if err := d.execDDL(Stmt{Op: OpAddColumn, Table: tableName, Column: &field}, m); err != nil {
				d.logw("sync:", tableName, "add column", field.Name, "skipped:", err)
			}
		}
		return d.syncIndexesAndTextSearch(m)
	}

	// 3. Retrieve existing columns
	existingCols, err := introspector.TableColumns(tableName)
	if err != nil {
		return wrapSyncErr(err)
	}

	// 4. Check if model implements RenameProvider. OldNames() returns map[string]string — a
	// pre-existing external contract (ormc-generated models implement it), not a map this
	// package allocates itself, so the no-map rule (AGENTS.md) doesn't reach it: we only ever
	// read from the caller-supplied map, never build one of our own.
	var oldNames map[string]string
	if rp, ok := m.(RenameProvider); ok {
		oldNames = rp.OldNames()
	}

	// 5. Reconcile Adds & Renames
	for _, field := range schema {
		if contains(existingCols, field.Name) {
			continue
		}
		oldName, hasOld := oldNames[field.Name] // nil-map read is safe: returns "", false
		if hasOld && contains(existingCols, oldName) {
			if err := d.execDDL(Stmt{Op: OpRenameColumn, Table: tableName, Column: &field, OldName: oldName}, m); err != nil {
				return wrapSyncErr(fmt.Errf("%s: rename column %s to %s: %v", tableName, oldName, field.Name, err))
			}
		} else {
			if err := d.execDDL(Stmt{Op: OpAddColumn, Table: tableName, Column: &field}, m); err != nil {
				return wrapSyncErr(fmt.Errf("%s: add column %s: %v", tableName, field.Name, err))
			}
		}
	}

	// 6. Release NOT NULL from the columns the model no longer requires
	if err := d.syncNotNull(tableName, schema, m); err != nil {
		return err
	}

	// 7. Reconcile Safe Drops — needs the DML half (Compile + Query) to ask
	// whether a column about to be dropped still holds data. A connection
	// without it (a DDL-only migration transport) skips the drop rather than
	// dropping blind: losing a populated column is unrecoverable, and no
	// probe means no evidence it is empty.
	p, canProbe := d.conn.(prober)
	if !canProbe {
		if len(existingCols) > 0 {
			d.logw("sync:", tableName, "safe drop skipped: connection cannot probe for data")
		}
		return d.syncIndexesAndTextSearch(m)
	}

	for _, col := range existingCols {
		if schemaHasColumn(schema, col) || isRenameSource(oldNames, col) {
			continue
		}

		// Safe check: SELECT <col> FROM <table> WHERE <col> IS NOT NULL LIMIT 1 (a literal "1" is quoted as a column by
		// the postgres compiler) — this is a DML
		// read. Compiled with p's Compiler half (storage.Compiler) — the SAME conn used for
		// Exec, not the DDL compiler. ddl.Stmt/ddl.Op cannot express a SELECT with
		// conditions — don't try; reuse storage.Query/storage.Condition as-is for this one case.
		qCheck := storage.Query{
			Action:     storage.ActionReadAll,
			Table:      tableName,
			Columns:    []string{col},
			Conditions: []storage.Condition{storage.IsNotNull(col)},
			Limit:      1,
		}
		plan, err := p.Compile(qCheck, m)
		if err != nil {
			return wrapSyncErr(fmt.Errf("%s: check column %s before dropping it: %v", tableName, col, err))
		}
		rows, err := p.Query(plan.Query, plan.Args...)
		if err != nil {
			return wrapSyncErr(fmt.Errf("%s: check column %s before dropping it: %v", tableName, col, err))
		}
		hasData := rows.Next()
		rows.Close()
		if hasData {
			d.logw("sync:", tableName, "safe drop skip: column", col, "has data")
			continue
		}

		if err := d.execDDL(Stmt{Op: OpDropColumn, Table: tableName, ColumnName: col}, m); err != nil {
			return wrapSyncErr(fmt.Errf("%s: drop column %s: %v", tableName, col, err))
		}
	}
	return d.syncIndexesAndTextSearch(m)
}

// syncNotNull drops NOT NULL from every column the model does not require: a field that became optional, and a
// column the model lost but that is kept because it holds data. Left in place, it rejects every insert without it.
// A connection that cannot describe its columns (SchemaInspector) is left as it is.
func (d *DB) syncNotNull(tableName string, schema []model.Field, m model.Model) error {
	inspector, ok := d.conn.(SchemaInspector)
	if !ok {
		return nil
	}
	cols, err := inspector.Columns(tableName)
	if err != nil {
		return wrapSyncErr(err)
	}
	for _, col := range cols {
		if !col.NotNull || col.PK || requiresValue(schema, col.Name) {
			continue
		}
		if err := d.execDDL(Stmt{Op: OpDropNotNull, Table: tableName, ColumnName: col.Name}, m); err != nil {
			return wrapSyncErr(fmt.Errf("%s: make column %s optional: %v", tableName, col.Name, err))
		}
	}
	return nil
}

// requiresValue reports whether the model needs a value in col. A primary key and an auto-increment column are
// NOT NULL by what they are, whether or not the field says NotNull.
func requiresValue(schema []model.Field, col string) bool {
	for _, f := range schema {
		if f.Name == col {
			return f.NotNull || f.IsPK() || f.IsAutoInc()
		}
	}
	return false
}

func (d *DB) syncIndexesAndTextSearch(m model.Model) error {
	if err := d.syncIndexes(m); err != nil {
		return err
	}
	return d.syncTextSearch(m)
}

func (d *DB) syncIndexes(m model.Model) error {
	indexed, ok := m.(model.Indexed)
	if !ok {
		return nil
	}
	tableName := m.ModelName()
	for _, ix := range indexed.Indexes() {
		ix := ix
		if err := d.execDDL(Stmt{Op: OpCreateIndex, Table: tableName, Index: &ix}, m); err != nil {
			return wrapSyncErr(fmt.Errf("%s: create index %s: %v", tableName, model.IndexName(tableName, ix), err))
		}
	}
	return nil
}

func (d *DB) execDDL(s Stmt, m model.Model) error {
	q, args, err := d.ddlCompiler.CompileDDL(s, m)
	if err != nil {
		return err
	}
	_, err = d.conn.Exec(q, args...)
	return err
}

// contains, schemaHasColumn, isRenameSource: linear-scan helpers — no map[K]V anywhere in this
// repo (AGENTS.md). These lists are always tiny (one table's columns), a linear scan is free.
func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func schemaHasColumn(schema []model.Field, col string) bool {
	for _, f := range schema {
		if f.Name == col {
			return true
		}
	}
	return false
}

// isRenameSource reports whether col is the "from" side of any rename in oldNames. oldNames is
// read-only here (see step 4's comment) — this doesn't allocate a map, it reads one.
func isRenameSource(oldNames map[string]string, col string) bool {
	for _, old := range oldNames {
		if old == col {
			return true
		}
	}
	return false
}

func wrapSyncErr(err error) error {
	return err
}
