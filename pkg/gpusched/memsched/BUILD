load("//tools:defs.bzl", "go_library", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "memsched",
    srcs = ["memsched.go"],
    visibility = ["//:sandbox"],
)

go_test(
    name = "memsched_test",
    size = "small",
    srcs = ["memsched_test.go"],
    library = ":memsched",
)
