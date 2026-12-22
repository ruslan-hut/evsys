// Rollback for migration 006: Drop the charge_point_credentials index
//
// The hashes are kept: the passwords are set on the charge points by hand.
//
// Usage:
//   mongosh <database-name> 006_rollback.js

print("========================================");
print("Rollback 006: Drop charge_point_credentials index");
print("========================================");
print("");

try { db.charge_point_credentials.dropIndex("charge_point_id_unique"); print("Dropped charge_point_credentials.charge_point_id_unique"); }
catch (e) { print("charge_point_credentials.charge_point_id_unique not present: " + e.message); }

// Update schema version
db.schema_version.replaceOne(
    {},
    { version: 5, updated_at: new Date() },
    { upsert: true }
);
print("");
print("Schema version set back to 5");
print("Rollback 006 completed");
