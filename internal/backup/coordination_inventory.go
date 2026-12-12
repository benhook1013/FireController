package backup

import (
	"context"

	"github.com/benhook1013/FireController/internal/coordimport"
)

// Message provenance is the additive coordination-import v2 table. Compare its
// exact owning declaration, including deferred batch linkage, before reads.
func validateCoordinationMessagesPhysicalSchema(ctx context.Context, db sqlReader) error {
	rows, err := db.QueryContext(ctx, `SELECT type,CASE WHEN length(CAST(name AS BLOB))<=128 THEN name END,CASE WHEN length(CAST(sql AS BLOB))<=16384 THEN sql END FROM sqlite_schema WHERE tbl_name='coordination_import_messages' AND sql IS NOT NULL LIMIT 2`)
	if err != nil {
		return coordinationImportInventoryError(ctx, err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var kind, name, definition string
		if err := rows.Scan(&kind, &name, &definition); err != nil {
			return coordinationImportInventoryError(ctx, err)
		}
		if kind != "table" || name != "coordination_import_messages" || historyDefinitionSQL(definition) != historyDefinitionSQL(coordimport.MessageSchemaSQL()) {
			return schemaInventoryError(ctx)
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return coordinationImportInventoryError(ctx, err)
	}
	if count != 1 {
		return schemaInventoryError(ctx)
	}
	return nil
}
