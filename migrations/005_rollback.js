// Rollback for migration 005
//
// The index is NOT dropped: production had it before the migration, and it is
// the only guard against a duplicate transaction id. Only the schema version is
// set back.
//
// Usage:
//   mongosh <database-name> 005_rollback.js

print("========================================");
print("Rollback 005: transaction_id index is kept");
print("========================================");
print("");

db.schema_version.replaceOne(
    {},
    { version: 4, updated_at: new Date() },
    { upsert: true }
);
print("Schema version set back to 4");
print("Rollback 005 completed");
