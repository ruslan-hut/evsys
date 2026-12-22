// Verification for migration 006: unique charge_point_credentials index
//
// Usage:
//   mongosh <database-name> verify_006.js

print("========================================");
print("Verify 006: charge_point_credentials index");
print("========================================");
print("");

let failures = 0;

const index = db.charge_point_credentials.getIndexes().find(i => i.name === "charge_point_id_unique");
if (index && index.unique === true) {
    print("OK   charge_point_credentials.charge_point_id_unique present and unique");
} else {
    print("FAIL charge_point_credentials.charge_point_id_unique " + (index ? "is not unique" : "missing"));
    failures++;
}

const version = db.schema_version.findOne();
if (version && version.version >= 6) {
    print("OK   schema version is " + version.version);
} else {
    print("FAIL schema version is " + (version ? version.version : "missing") + ", expected >= 6");
    failures++;
}

print("");
if (failures === 0) {
    print("Verification passed");
} else {
    print("Verification FAILED: " + failures + " problem(s)");
}
