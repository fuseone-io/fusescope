package sqlmigration

import (
	"context"

	"github.com/fuseone-io/fusescope/pkg/factory"
	"github.com/fuseone-io/fusescope/pkg/sqlschema"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/migrate"
)

type addSecretIngestionKeys struct {
	sqlschema sqlschema.SQLSchema
}

func NewAddSecretIngestionKeysFactory(schema sqlschema.SQLSchema) factory.ProviderFactory[SQLMigration, Config] {
	return factory.NewProviderFactory(factory.MustNewName("add_secret_ingestion_keys"), func(context.Context, factory.ProviderSettings, Config) (SQLMigration, error) {
		return &addSecretIngestionKeys{sqlschema: schema}, nil
	})
}

func (migration *addSecretIngestionKeys) Register(migrations *migrate.Migrations) error {
	return migrations.Register(migration.Up, migration.Down)
}

func (migration *addSecretIngestionKeys) Up(ctx context.Context, db *bun.DB) error {
	operator := migration.sqlschema.Operator()
	statements := operator.CreateTable(&sqlschema.Table{
		Name: "ingestion_key",
		Columns: []*sqlschema.Column{
			{Name: "id", DataType: sqlschema.DataTypeText},
			{Name: "org_id", DataType: sqlschema.DataTypeText},
			{Name: "name", DataType: sqlschema.DataTypeText},
			{Name: "key_hash", DataType: sqlschema.DataTypeText},
			{Name: "kind", DataType: sqlschema.DataTypeText},
			{Name: "signals", DataType: sqlschema.DataTypeText},
			{Name: "tags", DataType: sqlschema.DataTypeText},
			{Name: "expires_at", DataType: sqlschema.DataTypeTimestamp, Nullable: true},
			{Name: "revoked_at", DataType: sqlschema.DataTypeTimestamp, Nullable: true},
			{Name: "rotation_id", DataType: sqlschema.DataTypeText, Nullable: true},
			{Name: "created_at", DataType: sqlschema.DataTypeTimestamp},
			{Name: "updated_at", DataType: sqlschema.DataTypeTimestamp},
		},
		PrimaryKeyConstraint: &sqlschema.PrimaryKeyConstraint{ColumnNames: []sqlschema.ColumnName{"id"}},
		ForeignKeyConstraints: []*sqlschema.ForeignKeyConstraint{
			{ReferencingColumnName: "org_id", ReferencedTableName: "organizations", ReferencedColumnName: "id"},
		},
	})
	statements = append(statements, operator.CreateIndex(&sqlschema.UniqueIndex{
		TableName: "ingestion_key", ColumnNames: []sqlschema.ColumnName{"key_hash"},
	})...)
	statements = append(statements, createIndexSQL("ingestion_key", []sqlschema.ColumnName{"org_id", "id"}))

	return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		for _, statement := range statements {
			if _, err := tx.ExecContext(ctx, string(statement)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (migration *addSecretIngestionKeys) Down(context.Context, *bun.DB) error {
	return nil
}
