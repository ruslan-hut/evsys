// Migration 005: Unique index on transactions.transaction_id
//
// Transaction ids come from a counter in evsys memory. The unique index makes a
// duplicate id fail the insert, which evsys then answers by refusing the start,
// instead of storing a second session under the same id. Production already has
// this index, created by hand; with the same name and specification createIndex
// does nothing there.
//
// Usage:
//   mongosh <database-name> 005_transaction_id.js

print("========================================");
print("Migration 005: Unique transaction_id");
print("========================================");
print("");

db.transactions.createIndex(
    { transaction_id: 1 },
    { name: "transaction_id_1", unique: true }
);
print("Created transactions.transaction_id_1 (unique)");

// Update schema version
db.schema_version.replaceOne(
    {},
    { version: 5, updated_at: new Date() },
    { upsert: true }
);
print("");
print("Schema version updated to 5");
print("Migration 005 completed");
