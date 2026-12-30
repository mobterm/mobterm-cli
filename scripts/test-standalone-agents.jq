# Only actual_version comes from the executable's --version output.
def matches_sample($version; $prefix):
  .installed == true and .supported == true and .probe_status == "ok" and
  .version == $version and .validation_reference == $version and
  .actual_version == ($prefix + $version);

length == 1 and
  (.[0].capabilities.antigravity | matches_sample($ENV.ANTIGRAVITY_TEST_VERSION; "")) and
  (.[0].capabilities.omp | matches_sample($ENV.OMP_TEST_VERSION; "omp/"))
