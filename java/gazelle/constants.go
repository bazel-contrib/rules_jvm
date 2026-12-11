package gazelle

// packagesKey is the name of a private attribute set on generated java_library
// rules. This attribute contains a list of package names (as type types.PackageName) it can be imported
// for. Note that the Java plugin currently uses package names, not classes, as its importable unit.
const packagesKey = "_java_packages"
const classesKey = "_java_classes"

// Test suites need friend visibility even when they provide no importable helpers.
const testPackagesKey = "_java_test_packages"

// Non-test helper classes declared inside a java_test_suite, emitted into "<suite>-test-lib".
const testSuiteHelperClassesKey = "_java_test_suite_helper_classes"
