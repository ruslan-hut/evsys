// Verification for migration 005: unique transaction_id index
//
// Usage:
//   mongosh <database-name> verify_005.js

print("========================================");
print("Verify 005: Unique transaction_id");
print("========================================");
print("");

let failures = 0;

const index = db.transactions.getIndexes().find(i => i.name === "transaction_id_1");
if (!index) {
    print("FAIL transactions.transaction_id_1 absent");
    failures++;
} else {
    const keys = JSON.stringify(index.key);
    if (keys === JSON.stringify({ transaction_id: 1 })) {
        print("OK   transactions.transaction_id_1 on " + keys);
    } else {
        print("FAIL transactions.transaction_id_1 keys = " + keys + ", expected {\"transaction_id\":1}");
        failures++;
    }
    if (index.unique === true) {
        print("OK   transactions.transaction_id_1 is unique");
    } else {
        print("FAIL transactions.transaction_id_1 is not unique");
        failures++;
    }
}

const duplicates = db.transactions.aggregate([
    { $group: { _id: "$transaction_id", n: { $sum: 1 } } },
    { $match: { n: { $gt: 1 } } },
    { $count: "ids" }
]).toArray();
if (duplicates.length === 0) {
    print("OK   no duplicate transaction_id");
} else {
    print("FAIL " + duplicates[0].ids + " duplicate transaction_id value(s)");
    failures++;
}

const version = db.schema_version.findOne();
if (version && version.version >= 5) {
    print("OK   schema version is " + version.version);
} else {
    print("FAIL schema version is " + (version ? version.version : "missing") + ", expected >= 5");
    failures++;
}

print("");
if (failures === 0) {
    print("Verification passed");
} else {
    print("Verification FAILED: " + failures + " problem(s)");
}
