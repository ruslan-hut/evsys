// Migration 006: Unique charge_point_id on charge_point_credentials
//
// The collection holds the password hash of each charge point. Only the index is
// created here; hashes are written by evsys -set-station-password.
//
// Usage:
//   mongosh <database-name> 006_charge_point_credentials.js

print("========================================");
print("Migration 006: charge_point_credentials index");
print("========================================");
print("");

db.charge_point_credentials.createIndex(
    { charge_point_id: 1 },
    { name: "charge_point_id_unique", unique: true }
);
print("Created charge_point_credentials.charge_point_id_unique");

// Update schema version
db.schema_version.replaceOne(
    {},
    { version: 6, updated_at: new Date() },
    { upsert: true }
);
print("");
print("Schema version updated to 6");
print("Migration 006 completed");
