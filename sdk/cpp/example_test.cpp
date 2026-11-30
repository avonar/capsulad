// Exercise the example's ABI negotiation without needing a daemon or runtime.
#define main capsulad_example_main
#include "example.cpp"
#undef main

#include <cassert>

int main() {
  capsulad_api api{};
  api.abi_major = CAPSULAD_ABI_MAJOR;
  // The table immediately before the run-bound additions must still load.
  api.struct_size = offsetof(capsulad_api, call_start_routed_run);
  assert(compatible_table(api));
  // The example requires the complete last_error field, not just its start.
  api.struct_size = offsetof(capsulad_api, last_error) + sizeof(api.last_error) - 1;
  assert(!compatible_table(api));
  api.struct_size = sizeof(api);
  ++api.abi_major;
  assert(!compatible_table(api));
}
