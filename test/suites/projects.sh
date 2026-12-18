# Use the default project.
test_projects_default() {
  # The default project is used by the default profile
  lxc project show default | grep -xF -- "- /1.0/profiles/default"

  # Containers and images are assigned to the default project
  ensure_import_testimage
  lxc init testimage c1 -d "${SMALL_ROOT_DISK}"
  lxc project show default | grep -xF -- "- /1.0/profiles/default"
  lxc project show default | grep -F -- "- /1.0/images/"
  lxc delete c1
}

# CRUD operations on project.
test_projects_crud() {
  # Create a project
  lxc project create foo

  # All features are enabled by default
  [ "$(lxc project get foo features.images)" = "true" ]
  [ "$(lxc project get foo features.profiles)" = "true" ]

  # Set a limit
  lxc project set foo limits.containers 10
  lxc project show foo | grep -F 'limits.containers: "10"'
  [ "$(lxc project get foo limits.containers)" = "10" ]

  # Trying to create a project with the same name fails
  ! lxc project create foo || false

  # Trying to create a project containing an underscore fails
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc project create foo_banned 2>&1)" = "Error: Project names may not contain underscores" ]

  # Trying to create a project containing emoji fails
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc project create 🦎-Gecko-Garage 2>&1)" = "Error: Name contains non-ASCII character '🦎'" ]

  # Trying to create a project containing other Unicode characters fails
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc project create café 2>&1)" = "Error: Name contains non-ASCII character 'é'" ]

  # Rename the project to a banned name fails
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc project rename foo bar_banned 2>&1)" = "Error: Project names may not contain underscores" ]

  # Rename the project to a name with emoji fails
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc project rename foo 🦎-bar 2>&1)" = "Error: Name contains non-ASCII character '🦎'" ]

  # Rename the project and check it occurs
  lxc project rename foo bar
  lxc project show bar

  # Edit the project
  lxc project set bar -p description "Bar project"
  [ "$(lxc project get bar -p description)" = "Bar project" ]

  # Edit the project config via PATCH. Existing key/value pairs should remain or be updated.
  lxc query -X PATCH -d '{"config" : {"limits.memory":"5GiB","features.images":"false"}}' /1.0/projects/bar
  [ "$(lxc project get bar features.images)" = "false" ]
  [ "$(lxc project get bar features.profiles)" = "true" ]
  [ "$(lxc project get bar limits.memory)" = "5GiB" ]
  [ "$(lxc project get bar limits.containers)" = "10" ]

  # Create a second project
  lxc project create foo

  # Trying to rename a project using an existing name fails
  ! lxc project rename bar foo || false

  lxc project switch foo
  lxc project list -f csv | grep -F "foo (current),"
  [ "$(lxc project get-current)" = "foo" ]

  # Turning off the profiles feature makes the project see the default profile
  # from the default project.
  lxc project set foo features.profiles false
  [ "$(lxc profile get default -p description)" = "Default LXD profile" ]

  # Turning on the profiles feature creates a project-specific default
  # profile.
  lxc project set foo features.profiles true
  [ "$(lxc profile get default -p description)" = "Default LXD profile for project foo" ]

  # Invalid config values are rejected.
  ! lxc project set foo garbage xxx || false

  lxc project switch default

  # Delete the projects
  lxc project delete foo
  lxc project delete bar

  # We're back to the default project
  lxc project list -f csv | grep -F "default (current),"
  [ "$(lxc project get-current local:)" = "default" ]
}

# Use containers in a project.
test_projects_containers() {
  lxc list --project default
  ! lxc list --project nonexistent || false

  # Create a project and switch to it
  lxc project create foo
  lxc project switch foo

  ensure_import_testimage

  # Add a root device to the default profile of the project
  pool="lxdtest-$(basename "${LXD_DIR}")"
  lxc profile device add default root disk path="/" pool="${pool}"

  # Create a container in the project
  lxc init testimage c1 -d "${SMALL_ROOT_DISK}"

  # The container is listed when using this project
  lxc list -c n | grep -wF c1
  lxc info c1 | grep -xF "Name: c1"

  # The container's volume is listed too.
  lxc storage volume list "${pool}" | grep -wF container | grep -wF c1

  # The root volume is reported through the instance, not as a storage volume, in the project used-by list.
  lxc query /1.0/projects/foo | jq --exit-status '.used_by | contains(["/1.0/instances/c1?project=foo"]) and (any(.[]; contains("/volumes/container/")) | not)'

  # Start the container
  lxc start c1
  [ "$(lxc list -f csv -c ns c1)" = "c1,RUNNING" ]
  [ "$(echo "abc" | lxc exec c1 cat)" = "abc" ]

  # The container can't be managed when using the default project
  lxc project switch default
  ! lxc list -c n | grep -wF c1 || false
  ! lxc info c1 || false
  ! lxc delete c1 || false
  ! lxc storage volume list "${pool}" | grep -wF container | grep -wF c1 || false

  # Trying to delete a project which is in use fails
  ! lxc project delete foo || false

  # Trying to change features of a project which is in use fails
  ! lxc project show foo| sed 's/features.profiles:.*/features.profiles: "false"/' | lxc project edit foo || false
  ! lxc project set foo "features.profiles" "false" || false
  lxc project show foo | grep -F 'features.profiles: "true"'

  # Create a container with the same name in the default project
  ensure_import_testimage
  lxc init testimage c1 -d "${SMALL_ROOT_DISK}"
  lxc start c1
  [ "$(lxc list -f csv -c ns c1)" = "c1,RUNNING" ]
  lxc stop --force c1

  # Delete the container
  lxc project switch foo

  lxc delete --force c1
  lxc image delete testimage

  # Delete the project
  lxc project delete foo

  # The container in the default project can still be used
  lxc start c1
  [ "$(lxc list -f csv -c ns c1)" = "c1,RUNNING" ]
  lxc delete --force c1
}

# Copy/move between projects
test_projects_copy() {
  ensure_import_testimage

  # Create a couple of projects
  lxc project create foo -c features.profiles=false -c features.images=false
  lxc project create bar -c features.profiles=false -c features.images=false

  # Create a container in the project
  lxc --project foo init testimage c1 -d "${SMALL_ROOT_DISK}"
  lxc --project foo copy c1 c1 --target-project bar
  lxc --project bar start c1
  lxc --project bar delete c1 -f

  lxc --project foo snapshot c1
  lxc --project foo snapshot c1

  lxc --project foo copy c1/snap0 c1 --target-project bar
  lxc --project bar start c1
  lxc --project bar delete c1 -f

  lxc --project foo copy c1 c1 --target-project bar
  lxc --project foo start c1
  lxc --project bar start c1

  lxc --project foo delete c1 -f
  lxc --project bar stop c1 -f
  lxc --project bar move c1 c1 --target-project foo
  lxc --project foo start c1
  lxc --project foo delete c1 -f

  # Move storage volume between projects
  pool="lxdtest-$(basename "${LXD_DIR}")"

  lxc --project foo storage volume create "${pool}" vol1 size=1MiB
  lxc --project foo --target-project bar storage volume move "${pool}"/vol1 "${pool}"/vol1

  # Moving a volume into a project must respect that project's limits.disk quota.
  lxc project set bar limits.disk=1MiB
  lxc --project foo storage volume create "${pool}" vol2 size=2MiB
  err="$(! lxc --project foo --target-project bar storage volume move "${pool}"/vol2 "${pool}"/vol2 2>&1 || echo fail)"
  [ "$(tail -1 <<< "${err}")" = 'Error: Failed checking if volume move allowed: Reached maximum aggregate value "1MiB" for "limits.disk" in project "bar"' ]
  lxc --project foo storage volume show "${pool}" vol2 > /dev/null
  lxc project unset bar limits.disk
  lxc --project foo --target-project bar storage volume move "${pool}"/vol2 "${pool}"/vol2

  # A volume in use cannot move to another project, as devices only refer to volumes of their own project.
  lxc --project foo storage volume create "${pool}" vol3 size=1MiB
  lxc --project foo init testimage c2 -d "${SMALL_ROOT_DISK}"
  lxc --project foo storage volume attach "${pool}" vol3 c2 /mnt
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc --project foo --target-project bar storage volume move "${pool}"/vol3 "${pool}"/vol3 2>&1)" = "Error: The storage volume is still in use" ]
  lxc --project foo storage volume show "${pool}" vol3 > /dev/null
  lxc --project foo storage volume detach "${pool}" vol3 c2
  lxc --project foo --target-project bar storage volume move "${pool}"/vol3 "${pool}"/vol3
  lxc --project foo delete c2

  # A volume used by a profile is in use too, also when the move goes through a project without its own volumes.
  lxc project create baz -c features.storage.volumes=false -c features.profiles=false -c features.images=false
  lxc storage volume create "${pool}" vol4 size=1MiB
  lxc profile create vol4-user
  lxc profile device add vol4-user vol4 disk pool="${pool}" source=vol4 path=/mnt
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc --project baz --target-project bar storage volume move "${pool}"/vol4 "${pool}"/vol4 2>&1)" = "Error: The storage volume is still in use" ]
  lxc storage volume show "${pool}" vol4 > /dev/null
  lxc profile delete vol4-user
  lxc --project baz --target-project bar storage volume move "${pool}"/vol4 "${pool}"/vol4
  lxc project delete baz

  # Clean things up
  lxc --project bar storage volume delete "${pool}" vol1
  lxc --project bar storage volume delete "${pool}" vol2
  lxc --project bar storage volume delete "${pool}" vol3
  lxc --project bar storage volume delete "${pool}" vol4
  lxc project delete foo
  lxc project delete bar
}

# Use snapshots in a project.
test_projects_snapshots() {
  pool="lxdtest-$(basename "${LXD_DIR}")"

  echo "Create a project and switch to it"
  lxc project create foo
  lxc project switch foo

  echo "Import an image into the project"
  ensure_import_testimage foo

  echo "Add a root device to the default profile of the project"
  lxc profile device add default root disk path="/" pool="${pool}"

  echo "Create a container in the project"
  lxc init testimage c1 -d "${SMALL_ROOT_DISK}"

  sub_test "Check the optimized image volume is visible in the project"
  local fingerprint volumes
  fingerprint="$(lxc config get c1 volatile.base_image)"
  volumes="$(lxc storage volume list "${pool}" --format json)"
  lxc query "/1.0/storage-pools/${pool}" | jq --exit-status --arg fingerprint "${fingerprint}" --argjson volumes "${volumes}" '
    (.driver != "dir" and (.driver != "lvm" or (.config["lvm.thinpool_name"] // "") != "")) as $optimized |
    any($volumes[]; .type == "image" and .name == $fingerprint) == $optimized'

  echo "Create, rename, restore and delete a snapshot"
  lxc snapshot c1
  lxc info c1 | grep -wF snap0
  lxc config show c1/snap0 | grep -wF BusyBox
  lxc rename c1/snap0 c1/foo
  lxc restore c1 foo
  lxc delete c1/foo

  echo "Test copies"
  lxc snapshot c1
  lxc snapshot c1
  lxc copy c1 c2
  lxc delete c2

  echo "Create a snapshot in this project and another one in the default project"
  lxc snapshot c1

  lxc project switch default
  ensure_import_testimage
  lxc init testimage c1 -d "${SMALL_ROOT_DISK}"
  lxc snapshot c1
  lxc delete c1

  echo "Switch back to the project"
  lxc project switch foo

  echo "Delete the container"
  lxc delete c1

  echo "Delete the project"
  lxc image delete testimage
  lxc project delete foo

  echo "Create storage volume"
  lxc storage volume create "${pool}" testvol

  echo "Create project with \"features.storage.volumes\" disabled and switch to it"
  lxc project create bar -c features.storage.volumes=false
  lxc project switch bar

  echo "Import an image into the project"
  ensure_import_testimage bar

  echo "Add a root device to the default profile of the project"
  lxc profile device add default root disk path="/" pool="lxdtest-$(basename "${LXD_DIR}")"

  echo "Create a container in the project"
  lxc init testimage c1 -d "${SMALL_ROOT_DISK}"

  echo "Attach storage volume to the container"
  lxc storage volume attach "${pool}" testvol c1 /mnt

  echo "Check snapshot fails with disk volumes mode set to all-exclusive"
  [ "$(lxc snapshot c1 --disk-volumes=all-exclusive 2>&1 | grep -cF "Error: Project does not have features.storage.volumes enabled")" = 1 ]

  echo "Create a snapshot with default (root-only) mode"
  lxc snapshot c1 snap0

  echo "Check restore fails with disk volumes mode set to all-exclusive"
  [ "$(lxc restore c1 snap0 --disk-volumes=all-exclusive 2>&1 | grep -cF "Error: Project does not have features.storage.volumes enabled")" = 1 ]

  echo "Restore with default (root-only) mode should succeed"
  lxc restore c1 snap0

  echo "Cleanup"
  lxc storage volume detach "${pool}" testvol c1
  lxc storage volume delete "${pool}" testvol
  lxc project delete bar -f

  # Restoring an instance snapshot with an attached exclusive volume snapshot must still
  # be checked against the project's "limits.disk" quota.
  # Restoring doesn't change the attached volume's own config, so a quota that
  # already accounts for current usage must keep working.
  echo "Create a project with storage volumes enabled and switch to it"
  lxc project create baz -c features.storage.volumes=true
  lxc project switch baz

  ensure_import_testimage baz
  lxc profile device add default root disk path="/" pool="${pool}"

  echo "Create a container with an exclusively-attached storage volume and snapshot it"
  lxc init testimage c2 -d "${SMALL_ROOT_DISK}"
  lxc storage volume create "${pool}" exclusivevol size=10MiB
  lxc storage volume attach "${pool}" exclusivevol c2 /mnt
  lxc snapshot c2 snap0 --disk-volumes=all-exclusive

  echo "Check restore still succeeds under a quota that already accounts for current usage"
  lxc project set baz limits.disk=100MiB
  lxc restore c2 snap0 --disk-volumes=all-exclusive

  echo "Cleanup"
  lxc project unset baz limits.disk
  lxc storage volume detach "${pool}" exclusivevol c2
  lxc delete c2
  lxc storage volume delete "${pool}" exclusivevol
  lxc image delete testimage
  lxc project delete baz

  # A project without the key at all inherits its volumes from the default project just like one with the
  # key set to false, so every caller that acts on the instance's volumes must refuse it the same way.
  echo "Create a project that inherits its volumes and switch to it"
  lxc project create qux
  lxc project unset qux features.storage.volumes
  [ "$(lxc project get qux features.storage.volumes || echo fail)" = "" ]
  lxc project switch qux

  ensure_import_testimage qux
  lxc profile device add default root disk path="/" pool="${pool}"
  lxc init testimage c3 --device "${SMALL_ROOT_DISK}"

  echo "Check snapshot, restore and migration all refuse all-exclusive for an inheriting project"
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc snapshot c3 --disk-volumes=all-exclusive 2>&1)" = "Error: Project does not have features.storage.volumes enabled" ]
  lxc snapshot c3 snap0
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc restore c3 snap0 --disk-volumes=all-exclusive 2>&1)" = "Error: Project does not have features.storage.volumes enabled" ]
  # "lxc query" does not pick up the switched project, so the path has to name it.
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc query --request POST "/1.0/instances/c3?project=qux" --data '{"migration": true, "disk_volumes_mode": "all-exclusive"}' 2>&1)" = "Error: Project does not have features.storage.volumes enabled" ]
  [ "$(CLIENT_DEBUG="" SHELL_TRACING="" lxc query --request POST "/1.0/instances?project=qux" --data '{"name": "c4", "architecture": "'"$(uname -m)"'", "source": {"type": "migration", "mode": "push", "disk_volumes_mode": "all-exclusive"}}' 2>&1)" = "Error: Project does not have features.storage.volumes enabled" ]

  echo "Cleanup"
  lxc delete --force c3
  lxc image delete testimage
  lxc project switch default
  lxc project delete qux
}

# Use backups in a project.
test_projects_backups() {
  # Create a project and switch to it
  lxc project create foo
  lxc project switch foo

  # Add a root device to the default profile of the project
  lxc profile device add default root disk path="/" pool="lxdtest-$(basename "${LXD_DIR}")"

  # Create a container in the project
  lxc init --empty c1 -d "${SMALL_ROOT_DISK}"

  mkdir "${LXD_DIR}/non-optimized"

  # Create a backup.
  lxc export c1 "${LXD_DIR}/c1.tar.gz"
  tar -xzf "${LXD_DIR}/c1.tar.gz" -C "${LXD_DIR}/non-optimized"

  # Check tarball content
  [ -f "${LXD_DIR}/non-optimized/backup/index.yaml" ]
  [ -d "${LXD_DIR}/non-optimized/backup/container" ]

  # Delete the container
  lxc delete c1

  # Import the backup.
  lxc import "${LXD_DIR}/c1.tar.gz"
  lxc info c1
  lxc delete c1

  # Delete the project
  rm -rf "${LXD_DIR}/non-optimized/"
  lxc project delete foo
}

# Use private profiles in a project.
test_projects_profiles() {
  lxc profile list --project default
  ! lxc profile list --project nonexistent || false

  # Create a project and switch to it
  lxc project create foo
  lxc project switch foo

  # List profiles
  lxc profile list | grep -wF 'default'
  lxc profile show default | grep -xF 'description: Default LXD profile for project foo'

  # Create a profile in this project
  lxc profile create p1
  lxc profile list | grep -wF 'p1'

  # Set a config key on this profile
  lxc profile set p1 user.x y
  [ "$(lxc profile get p1 user.x)" = "y" ]

  # The profile is not visible in the default project
  lxc project switch default
  ! lxc profile list | grep -wF 'p1' || false

  # The profile is visible in the default project when --all-projects is used
  lxc profile list --all-projects | grep -wF 'p1'

  # A profile with the same name can be created in the default project
  lxc profile create p1

  # The same key can have a different value
  lxc profile set p1 user.x z
  [ "$(lxc profile get p1 user.x)" = "z" ]

  # Switch back to the project
  lxc project switch foo

  # The profile has still the original config
  [ "$(lxc profile get p1 user.x)" = "y" ]

  # Delete the profile from the project
  lxc profile delete p1

  # Delete the project
  lxc project delete foo

  # Delete the profile from the default project
  lxc profile delete p1

  # Try project copy
  lxc project create foo
  lxc profile set --project default default user.x z
  lxc profile copy --project default --target-project foo default bar
  # copy to an existing profile without --refresh should fail
  ! lxc profile copy --project default --target-project foo default bar || false
  lxc profile copy --project default --target-project foo default bar --refresh
  [ "$(lxc profile get --project foo bar user.x)" = "z" ]
  lxc profile copy --project default --target-project foo default bar-non-existent --refresh
  lxc profile delete bar --project foo
  lxc profile delete bar-non-existent --project foo
  lxc project delete foo
}

# Use global profiles in a project.
test_projects_profiles_default() {
  # Create a new project, without the features.profiles config.
  lxc project create -c features.profiles=false foo
  lxc project switch foo

  # Import an image into the project and grab its fingerprint
  ensure_import_testimage
  fingerprint="$(lxc image list -f csv -c F testimage)"

  # Create a container
  lxc init "${fingerprint}" c1 -d "${SMALL_ROOT_DISK}"

  # Switch back the default project
  lxc project switch default

  # Try updating the default profile
  lxc profile set default user.foo bar
  lxc profile unset default user.foo

  # Create a container in the default project as well.
  ensure_import_testimage
  lxc init testimage c1 -d "${SMALL_ROOT_DISK}"

  # If we look at the global profile we see that it's being used by both the
  # container in the above project and the one we just created.
  lxc profile show default | grep -xF -- '- /1.0/instances/c1'
  lxc profile show default | grep -xF -- '- /1.0/instances/c1?project=foo'

  lxc delete c1

  lxc project switch foo

  # Delete the project
  lxc delete c1
  lxc image delete "${fingerprint}"
  lxc project delete foo

  # Create another project using --storage and --network flags
  lxc project create bar --storage default --network lxdbr0

  # Ensure default profile properly set up
  lxc profile show default --project bar | grep -F "network: lxdbr0"
  lxc profile show default --project bar | grep -F "pool: default"

  # Delete project
  lxc project delete bar

  # Ensure failure when --network and features.networks=true used together
  ! lxc project create bar --network lxdbr0 -c features.networks=true || false

  sub_test "features.networks requires features.profiles"

  # Ensure failure when features.networks=true and features.profiles=false used together
  ! lxc project create bar -c features.networks=true -c features.profiles=false || false

  # Ensure features.profiles cannot be disabled while features.networks is enabled
  lxc project create bar -c features.networks=true
  ! lxc project set bar features.profiles false || false
  ! lxc project unset bar features.profiles || false

  # Disabling both features at once is allowed
  lxc project set bar features.networks=false features.profiles=false
  lxc project delete bar
}

# Use private images in a project.
test_projects_images() {
  lxc image list --project default
  ! lxc image list --project nonexistent || false
  lxc image alias list --project default
  ! lxc image alias list --project nonexistent || false

  # Create a project and switch to it
  lxc project create foo
  lxc project switch foo

  # Import an image into the project and grab its fingerprint
  ensure_import_testimage
  fingerprint="$(lxc image list -f csv -c F testimage)"

  # The imported image is not visible in the default project.
  lxc project switch default
  ! lxc image list | grep -F "${fingerprint}" || false

  # Switch back to the project and clean it up.
  lxc project switch foo
  lxc image delete "${fingerprint}"

  # Now Import an image into the project assigning it an alias
  deps/import-busybox --project foo --alias foo-image

  # The image alias shows up in the project
  lxc image list | grep -wF foo-image

  # However the image alias is not visible in the default project.
  lxc project switch default
  ! lxc image list | grep -wF foo-image || false

  # Let's import the same image in the default project
  ensure_import_testimage

  # Switch back to the project.
  lxc project switch foo

  # The image alias from the default project is not visible here
  ! lxc image list | grep -wF testimage || false

  # Rename the image alias in the project using the same it has in the default
  # one.
  lxc image alias rename foo-image testimage

  # Create another alias for the image
  lxc image alias create egg-image "${fingerprint}"

  # Delete the old alias
  lxc image alias delete testimage

  # Delete the project and image altogether
  lxc image delete egg-image
  lxc project delete foo

  # We automatically switched to the default project, which still has the alias
  lxc image list | grep -wF testimage
}

# Use global images in a project.
test_projects_images_default() {
  # Make sure that there's an image in the default project
  ensure_import_testimage

  # Create a new project, without the features.images config.
  lxc project create foo --config features.images=false
  lxc project switch foo

  # Create another project, without the features.images config.
  lxc project create bar --config features.images=false

  # The project can see images from the default project
  lxc image list | grep -wF testimage

  # The image from the default project has correct profile assigned
  fingerprint="$(lxc image list -f csv -c F testimage)"
  lxc query "/1.0/images/${fingerprint}?project=foo" | jq --exit-status '.profiles[0] == "default"'

  # The project can delete images in the default project
  lxc image delete testimage

  # Images imported into the project show up in the default project
  deps/import-busybox --project foo --alias foo-image
  lxc image list | grep -wF foo-image
  lxc project switch default
  lxc image list | grep -wF foo-image

  # Correct profile assigned to images from another project
  fingerprint="$(lxc image list --format json | jq --exit-status --raw-output '.[] | select(.aliases[0].name == "foo-image") | .fingerprint')"
  lxc query "/1.0/images/${fingerprint}?project=bar" | jq --exit-status '.profiles[0] == "default"'

  lxc image delete foo-image

  lxc project delete bar
  lxc project delete foo
}

# Test creating and rebuilding an instance from a local image located in a different project.
test_projects_instance_creation() {
  # Create projects for images and instances.
  lxc project create img-proj
  lxc project create inst-proj

  # Import an image into the image project.
  ensure_import_testimage img-proj

  # Add a root device to the default profile of the instance project.
  lxc profile device add default root disk path="/" pool="lxdtest-$(basename "${LXD_DIR}")" --project inst-proj

  # Test lxc init.
  lxc init testimage c1 -d "${SMALL_ROOT_DISK}" --project img-proj --target-project inst-proj

  # Verify the container was created in inst-proj.
  lxc list --project inst-proj -c n -f csv | grep -wF "c1"

  # Test lxc launch.
  lxc launch testimage c2 -d "${SMALL_ROOT_DISK}" --project img-proj --target-project inst-proj

  # Verify the container was created and is running in inst-proj.
  lxc list --project inst-proj -c ns -f csv | grep -wF "c2,RUNNING"

  # Test lxc rebuild. Rebuild the stopped container.
  lxc rebuild testimage c1 --project img-proj --target-project inst-proj

  # Clean up instances from the first phase.
  lxc delete -f c1 c2 --project inst-proj

  # Test relying only on the "--target-project" flag while being in the image project.
  lxc project switch img-proj

  # Test lxc init.
  lxc init testimage c1 -d "${SMALL_ROOT_DISK}" --target-project inst-proj
  lxc list --project inst-proj -c n -f csv | grep -wF "c1"

  # Test lxc launch.
  lxc launch testimage c2 -d "${SMALL_ROOT_DISK}" --target-project inst-proj
  lxc list --project inst-proj -c ns -f csv | grep -wF "c2,RUNNING"

  # Test lxc rebuild.
  lxc rebuild testimage c1 --target-project inst-proj

  # Switch back to default project.
  lxc project switch default

  # Clean up instances.
  lxc delete -f c1 c2 --project inst-proj

  # Test relying only on the "--project" flag. In this case, it should specify both the image project and the instance project.

  # Add a root device to the default profile of the image project since we will create an instance there.
  lxc profile device add default root disk path="/" pool="lxdtest-$(basename "${LXD_DIR}")" --project img-proj

  # Test lxc init.
  lxc init testimage c1 -d "${SMALL_ROOT_DISK}" --project img-proj
  lxc list --project img-proj -c n -f csv | grep -wF "c1"

  # Test lxc launch.
  lxc launch testimage c2 -d "${SMALL_ROOT_DISK}" --project img-proj
  lxc list --project img-proj -c ns -f csv | grep -wF "c2,RUNNING"

  # Test lxc rebuild.
  lxc rebuild testimage c1 --project img-proj

  # Clean up instances from the final phase.
  lxc delete -f c1 c2 --project img-proj

  # Clean up image and projects.
  lxc image delete testimage --project img-proj
  lxc project delete inst-proj
  lxc project delete img-proj
}

# Interaction between projects and storage pools.
test_projects_storage() {
  pool="lxdtest-$(basename "${LXD_DIR}")"
  lxd_backend=$(storage_backend "$LXD_DIR")

  lxc storage volume list "${pool}" --project default
  ! lxc storage volume list "${pool}" --project nonexistent || false
  if [ "${lxd_backend}" = "ceph" ] && [ -n "${LXD_CEPH_CEPHOBJECT_RADOSGW:-}" ]; then
    create_object_storage_pool s3
    lxc storage bucket list s3 --project default
    ! lxc storage bucket list s3 --project nonexistent || false
    delete_object_storage_pool s3
  fi

  lxc storage volume create "${pool}" vol

  lxc project create foo -c features.storage.volumes=false
  lxc project switch foo

  lxc storage volume list "${pool}" | grep -wF custom | grep -wF vol

  lxc storage volume delete "${pool}" vol

  lxc project switch default

  ! lxc storage volume list "${pool}" | grep -wF custom | grep -F vol || false

  lxc project set foo features.storage.volumes=true
  lxc storage volume create "${pool}" vol
  lxc project switch foo
  ! lxc storage volume list "${pool}" | grep -wF custom | grep -wF vol || false

  lxc storage volume create "${pool}" vol
  lxc storage volume delete "${pool}" vol

  lxc storage volume create "${pool}" vol2

  # Custom volumes are the only storage volumes in the project used-by list.
  lxc query /1.0/projects/foo | jq --exit-status --arg pool "${pool}" '.used_by | contains(["/1.0/storage-pools/\($pool)/volumes/custom/vol2?project=foo"])'

  lxc project switch default
  ! lxc storage volume list "${pool}" | grep -wF custom | grep -wF vol2 || false

  # Volume state for the usage column is requested from the volume's project.
  lxc storage volume list "${pool}" --all-projects -f csv -c nU | grep -xE "vol2,[0-9.]+(B|[KMGTPE]iB)"

  lxc project switch foo
  lxc storage volume delete "${pool}" vol2

  lxc project switch default
  lxc storage volume delete "${pool}" vol
  lxc project delete foo
}

# Interaction between projects and networks.
test_projects_network() {
  lxc network list --project default
  ! lxc network list --project nonexistent || false
  lxc network zone list --project default
  ! lxc network zone list --project nonexistent || false
  lxc network acl list --project default
  ! lxc network acl list --project nonexistent || false

  # Standard bridge with random subnet and a bunch of options
  network="lxdt$$"
  lxc network create "${network}" ipv4.address=none ipv6.address=none

  lxc project create foo
  lxc project switch foo

  # Import an image into the project
  ensure_import_testimage foo

  # Add a root device to the default profile of the project
  lxc profile device add default root disk path="/" pool="lxdtest-$(basename "${LXD_DIR}")"

  # Create a container in the project
  lxc init -n "${network}" testimage c1 -d "${SMALL_ROOT_DISK}"

  lxc network show "${network}" | grep -xF -- "- /1.0/instances/c1?project=foo"

  # Delete the container
  lxc delete c1

  # Delete the project
  lxc image delete testimage
  lxc project delete foo

  lxc network delete "${network}"
}

# Set resource limits on projects.
test_projects_limits() {
  # Create a project
  lxc project create p1

  # Instance limits validation
  ! lxc project set p1 limits.containers xxx || false
  ! lxc project set p1 limits.virtual-machines -1 || false

  lxc project switch p1

  # Add a root device to the default profile of the project and import an image.
  pool="lxdtest-$(basename "${LXD_DIR}")"
  lxc profile device add default root disk path="/" pool="${pool}"

  # Test per-pool limits.
  lxc storage create limit1 dir
  lxc storage create limit2 dir

  lxc project set p1 limits.disk=50MiB
  lxc project set p1 limits.disk.pool.limit1=0
  lxc project set p1 limits.disk.pool.limit2=0

  ! lxc storage list | grep -F limit1 || false
  ! lxc storage list | grep -F limit2 || false

  lxc storage volume create "${pool}" foo size=10MiB
  ! lxc storage volume create "${pool}" bar size=50MiB || false
  lxc storage volume delete "${pool}" foo

  ! lxc storage volume create limit1 foo size=10GiB || false
  ! lxc storage volume create limit2 foo size=10GiB || false

  lxc project set p1 limits.disk.pool.limit1=10MiB
  lxc project set p1 limits.disk.pool.limit2=10MiB
  lxc storage volume create limit1 foo size=10MiB
  ! lxc storage volume create limit1 bar size=10MiB || false
  lxc storage volume create limit2 foo size=10MiB
  ! lxc storage volume create limit2 bar size=10MiB || false

  sub_test "Uploads are bounded by limits.disk.pool.<name>"
  truncate -s 2MiB upload.iso
  # The upload itself is refused, not only the volume created from it.
  err="$(! lxc storage volume import limit1 ./upload.iso iso1 --type=iso 2>&1 || echo fail)"
  [[ "${err}" == *"exceeding quota of 0"* ]]
  ! lxc storage volume list limit1 -f csv -c n | grep -xF iso1 || false
  rm upload.iso

  sub_test "Volume PATCH is bounded by limits.disk.pool.<name>"
  if lxc query --wait -X PATCH "/1.0/storage-pools/limit1/volumes/custom/foo?project=p1" --data '{"config": {"size": "20MiB"}}'; then
    echo "ERROR: Volume PATCH exceeding limits.disk.pool.limit1 succeeded"
    exit 1
  fi

  [ "$(lxc storage volume get limit1 foo size)" = "10MiB" ]

  # Moving a volume into a pool must respect that pool's
  # limits.disk.pool.<name> quota.
  lxc storage volume create "${pool}" bar size=10MiB
  err="$(! lxc storage volume move "${pool}/bar" limit1/bar 2>&1 || echo fail)"
  [ "$(tail -1 <<< "${err}")" = 'Error: Failed checking if volume move allowed: Reached maximum aggregate value "10MiB" for "limits.disk.pool.limit1" in project "p1"' ]
  ! lxc storage volume list limit1 -f csv -c n | grep -xF bar || false
  lxc storage volume show "${pool}" bar > /dev/null
  lxc storage volume delete "${pool}" bar

  # Restoring a snapshot must still be checked against limits.disk without
  # spuriously failing (the volume's own config is unaffected by restore).
  lxc storage volume create "${pool}" baz size=10MiB
  lxc storage volume snapshot "${pool}" baz snap0
  lxc storage volume restore "${pool}" baz snap0
  lxc storage volume delete "${pool}" baz

  ! lxc storage volume create "${pool}" foo size=40MiB || false
  lxc storage volume delete limit1 foo
  lxc storage volume delete limit2 foo
  lxc storage volume create "${pool}" foo size=40MiB

  lxc storage volume delete "${pool}" foo
  lxc project unset p1 limits.disk.pool.limit1
  lxc project unset p1 limits.disk.pool.limit2
  lxc project unset p1 limits.disk

  # A same-project move to a different pool must not double-count the volume being
  # moved against the project's overall limits.disk quota (regression test for a bug
  # where the pre-move and post-move entries were both counted, wrongly rejecting a
  # move that doesn't change the project's total usage).
  lxc project set p1 limits.disk=10MiB
  lxc storage volume create "${pool}" qux size=10MiB
  lxc storage volume move "${pool}/qux" limit1/qux
  lxc storage volume delete limit1 qux
  lxc project unset p1 limits.disk

  lxc storage delete limit1
  lxc storage delete limit2

  # Cross-project copy: a snapshot's root disk pool must be validated against the
  # target instance's effective pool (as derived from the copy request), not the
  # source instance's pool. When a copy overrides the root disk pool, each
  # snapshot's root disk is rewritten to the target pool as it is persisted, so
  # the project-restriction preflight must validate snapshots against that pool.
  lxc storage create poolb dir

  lxc project create copysrc
  lxc project create copydst

  lxc profile device add default root disk path="/" pool="${pool}" --project copysrc
  lxc profile device add default root disk path="/" pool="${pool}" --project copydst

  # Give the target project a small budget on poolb.
  lxc project set copydst limits.disk.pool.poolb=20MiB

  # Source instance with a snapshot whose root disk is 30MiB, then shrink the
  # live root disk to 15MiB so only the snapshot exceeds the target budget. The
  # live size stays above the ext4 minimum so the shrink succeeds on lvm.
  lxc init --empty c1 --project copysrc -d root,size=30MiB
  lxc snapshot c1 --project copysrc
  lxc config device set c1 root size=15MiB --project copysrc

  # Copying into the target project while overriding the root disk pool to poolb
  # must be rejected. The 30MiB snapshot root disk, once rewritten to poolb,
  # exceeds the 20MiB budget.
  exit_code=0
  err_msg="$(lxc copy c1 c1 --project copysrc --target-project copydst -d root,pool=poolb 2>&1)" || exit_code=$?
  [[ "${exit_code}" -ne 0 ]]
  [[ "${err_msg}" == *'Snapshot "c1/snap0" cannot be placed'*"Reached maximum aggregate value"*"limits.disk.pool.poolb"* ]]
  ! lxc info c1 --project copydst || false

  # The live instance's 15MiB root disk is within budget, so an instance-only copy
  # (which omits the oversized snapshot) is accepted.
  lxc copy c1 c1 --project copysrc --target-project copydst --instance-only -d root,pool=poolb
  lxc delete c1 --project copydst

  lxc delete c1 --project copysrc
  lxc project delete copysrc
  lxc project delete copydst
  lxc storage delete poolb

  # Cross-project move: the same pool-scoped validation must apply on the move
  # path. A move that changes the storage pool (--storage) has each snapshot's
  # root disk rewritten to the target pool, so the restriction preflight must
  # validate snapshots against that pool.
  lxc storage create poolm dir

  lxc project create movesrc
  lxc project create movedst

  lxc profile device add default root disk path="/" pool="${pool}" --project movesrc
  lxc profile device add default root disk path="/" pool="${pool}" --project movedst

  lxc project set movedst limits.disk.pool.poolm=20MiB

  lxc init --empty c1 --project movesrc -d root,size=30MiB
  lxc snapshot c1 --project movesrc
  lxc config device set c1 root size=15MiB --project movesrc

  # Moving into the target project while changing the storage pool to poolm must
  # be rejected: the 30MiB snapshot root disk, once rewritten to poolm, exceeds
  # the 20MiB budget.
  exit_code=0
  err_msg="$(lxc move c1 c1 --project movesrc --target-project movedst --storage poolm 2>&1)" || exit_code=$?
  [[ "${exit_code}" -ne 0 ]]
  [[ "${err_msg}" == *'Snapshot "c1/snap0" cannot be placed'*"Reached maximum aggregate value"*"limits.disk.pool.poolm"* ]]
  # The source instance must be left untouched and nothing created in the target.
  lxc info c1 --project movesrc >/dev/null
  ! lxc info c1 --project movedst || false

  lxc delete c1 --project movesrc
  lxc project delete movesrc
  lxc project delete movedst
  lxc storage delete poolm

  # Create a couple of containers in the project.
  lxc init --empty c1
  lxc init --empty c2

  # Can't set the containers limit below the current count.
  ! lxc project set p1 limits.containers 1 || false

  # Can't create containers anymore after the limit is reached.
  lxc project set p1 limits.containers 2
  ! lxc init --empty c3 || false

  # Can't set the project's memory limit to a percentage value.
  ! lxc project set p1 limits.memory 10% || false

  # Can't set the project's memory limit because not all instances have
  # limits.memory defined.
  ! lxc project set p1 limits.memory 10GiB || false

  # Set limits.memory on the default profile.
  lxc profile set default limits.memory 1GiB

  # Can't set the memory limit below the current total usage.
  ! lxc project set p1 limits.memory 1GiB || false

  # Configure a valid project memory limit.
  lxc project set p1 limits.memory 3GiB

  # Validate that snapshots don't fail with limits.
  lxc snapshot c2
  lxc restore c2 snap0

  lxc delete c2

  # Create a new profile which does not define "limits.memory".
  lxc profile create unrestricted
  lxc profile device add unrestricted root disk path="/" pool="${pool}"

  # Can't create a new container without defining "limits.memory"
  ! lxc init --empty c2 -p unrestricted || false

  # Can't create a new container if "limits.memory" is too high
  ! lxc init --empty c2 -p unrestricted -c limits.memory=4GiB || false

  # Can't create a new container if "limits.memory" is a percentage
  ! lxc init --empty c2 -p unrestricted -c limits.memory=10% || false

  # No error occurs if we define "limits.memory" and stay within the limits.
  lxc init --empty c2 -p unrestricted -c limits.memory=1GiB

  # Can't change the container's "limits.memory" if it would overflow the limit.
  ! lxc config set c2 limits.memory=4GiB || false

  # Can't unset the instance's "limits.memory".
  ! lxc config unset c2 limits.memory || false

  # Can't unset the default profile's "limits.memory", as it would leave c1
  # without an effective "limits.memory".
  ! lxc profile unset default limits.memory || false

  # Can't check the default profile's "limits.memory" to a value that would
  # violate project's limits.
  ! lxc profile set default limits.memory=4GiB || false

  # Can't change limits.memory to a percentage.
  ! lxc profile set default limits.memory=10% || false
  ! lxc config set c2 limits.memory=10% || false

  # It's possible to change both a profile and an instance memory limit, if they
  # don't break the project's aggregate allowance.
  lxc profile set default limits.memory=2GiB
  lxc config set c2 limits.memory=512MiB

  # Can't set the project's processes limit because no instance has
  # limits.processes defined.
  ! lxc project set p1 limits.processes 100 || false

  # Set processes limits on the default profile and on c2.
  lxc profile set default limits.processes=50
  lxc config set c2 limits.processes=50

  # Can't set the project's processes limit if it's below the current total.
  ! lxc project set p1 limits.processes 75 || false

  # Set the project's processes limit.
  lxc project set p1 limits.processes 150

  # Changing profile and instance processes limits within the aggregate
  # project's limit is fine.
  lxc profile set default limits.processes=75
  lxc config set c2 limits.processes=75

  # Changing profile and instance processes limits above the aggregate project's
  # limit is not possible.
  ! lxc profile set default limits.processes=80 || false
  ! lxc config set c2 limits.processes=80 || false

  # Changing the project's processes limit below the current aggregate amount is
  # not possible.
  ! lxc project set p1 limits.processes 125 || false

  # Set a cpu limit on the default profile and on the instance, with c2
  # using CPU pinning.
  lxc profile set default limits.cpu=2
  lxc config set c2 limits.cpu=0,1

  # It's not possible to set the project's cpu limit since c2 is using CPU
  # pinning.
  ! lxc project set p1 limits.cpu 4 || false

  # Change c2's from cpu pinning to a regular cpu count limit.
  lxc config set c2 limits.cpu=2

  # Can't set the project's cpu limit below the current aggregate count.
  ! lxc project set p1 limits.cpu 3 || false

  # Set the project's cpu limit
  lxc project set p1 limits.cpu 4

  # Can't update the project's cpu limit below the current aggregate count.
  ! lxc project set p1 limits.cpu 3 || false

  # Changing profile and instance cpu limits above the aggregate project's
  # limit is not possible.
  ! lxc profile set default limits.cpu=3 || false
  ! lxc config set c2 limits.cpu=3 || false

  # CPU limits can be updated if they stay within limits.
  lxc project set p1 limits.cpu 7
  lxc profile set default limits.cpu=3
  lxc config set c2 limits.cpu=3

  # Can't set the project's disk limit because not all instances have
  # the "size" config defined on the root device.
  ! lxc project set p1 limits.disk 1GiB || false

  # Set a disk limit on the default profile and also on instance c2
  lxc profile device set default root size=100MiB
  lxc config device add c2 root disk path="/" pool="${pool}" size=50MiB

  lxd_backend=$(storage_backend "$LXD_DIR")
  if [ "${lxd_backend}" = "lvm" ]; then
    # Can't set the project's disk limit because not all volumes have
    # the "size" config defined.
    pool1="lxdtest1-$(basename "${LXD_DIR}")"
    lxc storage create "${pool1}" lvm size=1GiB
    lxc storage volume create "${pool1}" v1
    ! lxc project set p1 limits.disk 1GiB || false
    lxc storage volume delete "${pool1}" v1
    lxc storage delete "${pool1}"
  fi

  # Create a custom volume without any size property defined.
  lxc storage volume create "${pool}" v1

  # Set a size on the custom volume.
  lxc storage volume set "${pool}" v1 size 50MiB

  # Can't set the project's disk limit below the current aggregate count.
  ! lxc project set p1 limits.disk 190MiB || false

  # Set the project's disk limit
  lxc project set p1 limits.disk 250MiB

  # Can't update the project's disk limit below the current aggregate count.
  ! lxc project set p1 limits.disk 190MiB || false

  # Changing profile or instance root device size or volume size above the
  # aggregate project's limit is not possible.
  ! lxc profile device set default root size=160MiB || false
  ! lxc config device set c2 root size 110MiB || false
  ! lxc storage volume set "${pool}" v1 size 110MiB || false

  # Can't create a custom volume without specifying a size.
  ! lxc storage volume create "${pool}" v2 || false

  # Disk limits can be updated if they stay within limits.
  lxc project set p1 limits.disk 204900KiB
  lxc profile device set default root size=90MiB
  lxc config device set c2 root size 60MiB

  # Can't upload an image if that would exceed the current quota.
  ! deps/import-busybox --project p1 --template start --alias otherimage || false

  # Can't export publish an instance as image if that would exceed the current
  # quota.
  ! lxc publish c1 --alias=c1image || false

  # Run the following part of the test only against the dir or zfs backend,
  # since it on other backends it requires resize the rootfs to a value which is
  # too small for resize2fs.
  if [ "${lxd_backend}" = "dir" ] || [ "${lxd_backend}" = "zfs" ]; then
    # Add a remote LXD to be used as image server.
    local LXD_REMOTE_DIR
    LXD_REMOTE_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)

    # Switch to default project to spawn new LXD server, and then switch back to p1.
    lxc project switch default
    spawn_lxd "${LXD_REMOTE_DIR}" true
    lxc project switch p1

    LXD_REMOTE_ADDR=$(< "${LXD_REMOTE_DIR}/lxd.addr")
    LXD_DIR=${LXD_REMOTE_DIR} deps/import-busybox --alias remoteimage --template start --public

    token="$(LXD_DIR=${LXD_REMOTE_DIR} lxc config trust add --name foo -q)"
    lxc remote add l2 "${LXD_REMOTE_ADDR}" --token "${token}"

    # Relax all constraints except the disk limits, which won't be enough for the
    # image to be downloaded.
    lxc profile device set default root size=500KiB
    lxc project set p1 limits.disk 111MiB
    lxc project unset p1 limits.containers
    lxc project unset p1 limits.cpu
    lxc project unset p1 limits.memory
    lxc project unset p1 limits.processes

    # Can't download a remote image if that would exceed the current quota.
    ! lxc init l2:remoteimage c3 || false
  fi

  lxc storage volume delete "${pool}" v1
  lxc delete c1 c2
  lxc profile delete unrestricted

  lxc project switch default
  lxc project delete p1

  # Start with clean project.
  lxc project create p1
  lxc project switch p1

  # Relaxing restricted.containers.lowlevel to 'allow' makes it possible set
  # low-level keys.
  lxc project set p1 restricted.containers.lowlevel allow

  # Add a root device to the default profile of the project and import an image.
  pool="lxdtest-$(basename "${LXD_DIR}")"
  lxc profile device add default root disk path="/" pool="${pool}"

  # Create a couple of containers in the project.
  lxc init --empty c1 -c limits.memory=1GiB -d "${SMALL_ROOT_DISK}"
  lxc init --empty c2 -c limits.memory=1GiB -d "${SMALL_ROOT_DISK}"

  lxc export c1
  lxc delete c1

  # Configure a valid project memory limit.
  lxc project set p1 limits.memory 1GiB

  # Can't import the backup as it would exceed the 1GiB project memory limit.
  ! lxc import c1.tar.gz || false

  rm c1.tar.gz
  lxc delete c2
  lxc project switch default
  lxc project delete p1

  if [ "${lxd_backend}" = "dir" ] || [ "${lxd_backend}" = "zfs" ]; then
    lxc remote remove l2
    kill_lxd "$LXD_REMOTE_DIR"
  fi
}

test_projects_restrictions() {
  run_projects_restrictions local # Unix socket

  ensure_has_localhost_remote "${LXD_ADDR}" # Unrestricted TLS client
  run_projects_restrictions localhost

  LXD_CONF1=$(mktemp -d -p "${TEST_DIR}" XXX)
  LXD_CONF="${LXD_CONF1}" gen_cert_and_key "client"
  trust_token="$(lxc config trust add --name test-user1 --quiet --restricted)"
  LXD_CONF="${LXD_CONF1}" lxc remote add restricted "${trust_token}"
  LXD_CONF="${LXD_CONF1}" run_projects_restrictions restricted # Restricted TLS client

  LXD_CONF2=$(mktemp -d -p "${TEST_DIR}" XXX)
  LXD_CONF="${LXD_CONF2}" gen_cert_and_key "client"
  lxc auth group create test-group
  pending_identity_token="$(lxc auth identity create tls/test-user2 --quiet --group test-group)"
  LXD_CONF="${LXD_CONF2}" lxc remote add fine-grained "${pending_identity_token}"
  LXD_CONF="${LXD_CONF2}" run_projects_restrictions fine-grained # Fine-grained TLS client

  lxc config trust remove "$(cert_fingerprint "${LXD_CONF1}/client.crt")"
  lxc auth identity delete tls/test-user2
  rm -rf "${LXD_CONF1}" "${LXD_CONF2}"
}

test_projects_restrictions_profile_inheritance() {
  # A restricted project that inherits the default project's profiles must not
  # receive forbidden configuration through an update to a shared profile.

  # Earlier tests in the shared daemon leave profiles in the default project. A
  # project that inherits the default profiles sees all of them, so an inherited
  # profile that carries forbidden low-level config would make instance creation
  # in the restricted project fail. Delete every profile but the default one, so
  # the restricted project inherits a known-clean set.
  for profile in $(lxc profile list --format csv -c n); do
    if [ "${profile}" != "default" ]; then
      lxc profile delete "${profile}"
    fi
  done

  # Create a restricted project that inherits the default project's profiles
  # (features.profiles unset, so the project borrows the default profile).
  # Allow unmanaged NICs, because the inherited default profile carries a p2p
  # eth0 that the test harness adds, and a restricted project blocks it otherwise.
  lxc project create proj-prop \
    -c features.profiles= \
    -c features.images=false \
    -c restricted=true \
    -c restricted.devices.nic=allow \
    -c restricted.containers.privilege=unprivileged

  # The inherited default profile is visible in the project.
  lxc profile list --project proj-prop --format csv -c n | grep -xF default

  # A container in the restricted project that uses the shared default profile.
  lxc init --empty c1 --project proj-prop

  # Setting a forbidden key directly on the instance is rejected.
  ! lxc config set c1 security.privileged=true --project proj-prop || false

  # Setting the same forbidden key on the shared default profile must also be
  # rejected, because it would propagate to the restricted project's instance.
  ! lxc profile set default security.privileged=true || false

  # Low-level keys forbidden in the restricted project are rejected the same way.
  ! lxc profile set default raw.lxc="lxc.hook.pre-start=" || false

  # The forbidden configuration did not reach the instance.
  [ -z "$(lxc config get c1 security.privileged --project proj-prop --expanded || echo fail)" ]

  # An allowed key on the shared profile still updates and propagates.
  lxc profile set default user.greeting=hello
  [ "$(lxc config get c1 user.greeting --project proj-prop --expanded)" = "hello" ]
  lxc profile unset default user.greeting

  # Relaxing the restriction lets the previously forbidden update through.
  lxc project set proj-prop restricted.containers.privilege=allow
  lxc profile set default security.privileged=true
  [ "$(lxc config get c1 security.privileged --project proj-prop --expanded)" = "true" ]
  lxc profile unset default security.privileged

  # Clean up.
  lxc delete c1 --project proj-prop
  lxc project delete proj-prop
}

# Set restrictions on projects.
run_projects_restrictions() {
  # Switch to the given remote. The remote name tells us what kind of access we have. We'll use the local: remote when
  # we need to perform privileged actions to set up test assertions.
  remote="${1}"
  lxc remote switch "${remote}"

  # Add a managed network.
  netManaged="lxd$$"
  lxc network create "local:${netManaged}" ipv4.address=none ipv6.address=none

  netUnmanaged="${netManaged}-unm"
  ip link add "${netUnmanaged}" type bridge

  # Create a project
  lxc project create local:p1 -c features.storage.volumes=false

  # A second, unrestricted project used to construct instances with config that would be
  # forbidden in "p1", so that moving them into "p1" can be checked.
  lxc project create local:p2 -c features.storage.volumes=false -c features.profiles=false

  # Grant access to the projects.
  if [ "${remote}" = "restricted" ]; then
    # For the restricted client we need to grant access to the projects first.
    # shellcheck disable=SC2153
    fingerprint="$(cert_fingerprint "${LXD_CONF}/client.crt")"
    lxc config trust show "${fingerprint}" | sed -e 's/projects: \[\]/projects: ["p1", "p2"]/' | lxc config trust edit "local:${fingerprint}"
  elif [ "${remote}" = "fine-grained" ]; then
    # For the fine grained client we'll grant (almost) equivalent access to the restricted certificate, with the exception
    # that networks in the default project can never be modified by this user via the "punching through" that the feature flags allow
    # with restricted certs.
    lxc auth group permission add local:test-group project p1 operator
    lxc auth group permission add local:test-group project p2 operator
    lxc auth group permission add local:test-group project default can_view
    lxc auth group permission add local:test-group project default can_view_networks
    lxc auth group permission add local:test-group server can_view_unmanaged_networks
    # p2 has features.profiles=false, so it borrows the default project's profiles. Project-level
    # can_view does not cascade to viewing individual profiles, so grant that explicitly.
    lxc auth group permission add local:test-group profile default can_view project=default
  fi

  # Switch to the project. Also switch the local remote if not already set.
  lxc project switch p1
  if [ "${remote}" != "local" ]; then
    lxc remote switch local
    lxc project switch p1
    lxc remote switch "${remote}"
  fi

  # Check with restricted unset and restricted.devices.nic unset that managed & unmanaged networks are accessible.
  lxc network list | grep -wF "${netManaged}"
  lxc network list | grep -wF "${netUnmanaged}"
  lxc network show "${netManaged}"
  lxc network show "${netUnmanaged}"
  if [ "${remote}" = "local" ] || [ "${remote}" = "localhost" ] || [ "${remote}" = "fine-grained" ]; then
    lxc network list --all-projects | grep -wF "${netManaged}"
    lxc network list --all-projects | grep -wF "${netUnmanaged}"
  else
    ! lxc network list --all-projects || false
  fi

  # Check with restricted unset and restricted.devices.nic=block that managed & unmanaged networks are accessible.
  lxc project set local:p1 restricted.devices.nic=block
  lxc network list | grep -wF "${netManaged}"
  lxc network list | grep -wF "${netUnmanaged}"
  lxc network show "${netManaged}"
  lxc network show "${netUnmanaged}"
  if [ "${remote}" = "local" ] || [ "${remote}" = "localhost" ] || [ "${remote}" = "fine-grained" ]; then
    lxc network list --all-projects | grep -wF "${netManaged}"
    lxc network list --all-projects | grep -wF "${netUnmanaged}"
  else
    ! lxc network list --all-projects || false
  fi

  # Check with restricted=true and restricted.devices.nic=block that managed & unmanaged networks are inaccessible.
  lxc project set local:p1 restricted=true
  ! lxc network list | grep -wF "${netManaged}"|| false
  ! lxc network show "${netManaged}" || false
  ! lxc network list | grep -wF "${netUnmanaged}"|| false
  ! lxc network show "${netUnmanaged}" || false
  if [ "${remote}" = "local" ] || [ "${remote}" = "localhost" ] || [ "${remote}" = "fine-grained" ]; then
    # Can view when performing an --all-projects request because the network is actually defined in the default project,
    # and the default project is not restricted.
    lxc network list --all-projects | grep -wF "${netManaged}"
    lxc network list --all-projects | grep -wF "${netUnmanaged}"
  else
    ! lxc network list --all-projects || false
  fi

  # Check with restricted=true and restricted.devices.nic=managed that managed networks are accessible and that
  # unmanaged networks are inaccessible.
  lxc project set local:p1 restricted.devices.nic=managed
  lxc network list | grep -wF "${netManaged}"
  lxc network show "${netManaged}"
  ! lxc network list | grep -wF "${netUnmanaged}"|| false
  if [ "${remote}" = "local" ] || [ "${remote}" = "localhost" ] || [ "${remote}" = "fine-grained" ]; then
    # Can view when performing an --all-projects request because the network is actually defined in the default project,
    # and the default project is not restricted.
    lxc network list --all-projects | grep -wF "${netManaged}"
    lxc network list --all-projects | grep -wF "${netUnmanaged}"
  else
    ! lxc network list --all-projects || false
  fi

  # Check with restricted.devices.nic=allow and restricted.networks.access set to a network other than the existing
  # managed and unmanaged ones that they are inaccessible.
  lxc project set local:p1 restricted.devices.nic=allow restricted.networks.access=foo
  ! lxc network list | grep -wF "${netManaged}"|| false
  ! lxc network show "${netManaged}" || false
  ! lxc network info "${netManaged}" || false
  if [ "${remote}" = "local" ] || [ "${remote}" = "localhost" ] || [ "${remote}" = "fine-grained" ]; then
    # Can view when performing an --all-projects request because the network is actually defined in the default project,
    # and the default project is not restricted.
    lxc network list --all-projects | grep -wF "${netManaged}"
  else
    ! lxc network list --all-projects || false
  fi

  ! lxc network list | grep -wF "${netUnmanaged}"|| false
  ! lxc network show "${netUnmanaged}" || false
  ! lxc network info "${netUnmanaged}" || false
  if [ "${remote}" = "local" ] || [ "${remote}" = "localhost" ] || [ "${remote}" = "fine-grained" ]; then
    # Can view when performing an --all-projects request because the network is actually defined in the default project,
    # and the default project is not restricted.
    lxc network list --all-projects | grep -F "${netUnmanaged}"
  else
    ! lxc network list --all-projects || false
  fi

  ! lxc network set "${netManaged}" user.foo=bah || false
  ! lxc network get "${netManaged}" ipv4.address || false
  ! lxc network info "${netManaged}" || false
  ! lxc network delete "${netManaged}" || false

  ! lxc profile device add default eth0 nic nictype=bridged parent="${netManaged}" || false
  ! lxc profile device add default eth0 nic nictype=bridged parent="${netUnmanaged}" || false

  # Check that the foo network cannot be created via project p1, even though it is specified in the access list
  ! lxc network create foo || false

  # Check that once foo does exist, it can be viewed and accessed but cannot be modified via project p1
  lxc network create local:foo --project default ipv4.address=none ipv6.address=none
  lxc network list | grep -wF "foo"
  lxc network show foo
  lxc network info foo
  lxc network get foo ipv4.address

  # Cannot modify or delete the foo network via p1
  ! lxc network set foo user.foo=bah || false
  ! lxc network delete foo || false
  ! lxc network rename foo bar || false

  # Restricted and fine-grained identities also cannot modify the foo network via the default project
  if [ "${remote}" = "restricted" ] || [ "${remote}" = "fine-grained" ]; then
    ! lxc network set foo user.foo=bah --project default || false
    ! lxc network delete foo --project default || false
  fi

  # Can use foo for instance devices
  lxc profile device add default eth0 nic network=foo

  if [ "${remote}" = "local" ] || [ "${remote}" = "localhost" ] || [ "${remote}" = "fine-grained" ]; then
    # Can view when performing an --all-projects request because the network is actually defined in the default project,
    # and the default project is not restricted.
    lxc network list --all-projects | grep -wF "foo"
  else
    ! lxc network list --all-projects || false
  fi

  # Clean up
  lxc profile device remove default eth0
  lxc network delete local:foo --project default
  ip link delete "${netUnmanaged}"

  # Disable restrictions to allow devices to be added to profile.
  lxc project set local:p1 restricted.networks.access="" restricted.devices.nic=managed restricted=false

  # Add a root device to the default profile of the project and import an image.
  pool="lxdtest-$(basename "${LXD_DIR}")"
  lxc profile device add local:default root disk path="/" pool="${pool}"

  # An empty restriction value is the same as an unset key, so enabling restrictions must still refuse the
  # host path disk of an existing instance.
  lxc init --empty local:c-disk --project p1
  lxc config device add local:c-disk host-path disk source="${TEST_DIR}" path=/mnt --project p1
  ! lxc query --request PATCH local:/1.0/projects/p1 --data '{"config": {"restricted": "true", "restricted.devices.disk": ""}}' || false
  [ "$(lxc project get local:p1 restricted)" = "false" ]
  lxc delete local:c-disk --project p1

  # Add a volume.
  lxc storage volume create "local:${pool}" "v-proj$$"

  # Enable all restrictions.
  lxc project set local:p1 restricted=true

  # It's not possible to create nested containers.
  ! lxc profile set default security.nesting=true || false
  ! lxc profile create nested <<< 'config: {security.nesting: "true"}' || false
  ! lxc init --empty c1 -c security.nesting=true || false

  # It's not possible to use forbidden low-level options
  ! lxc profile set default "raw.idmap=both 0 0" || false
  ! lxc init --empty c1 -c "raw.idmap=both 0 0" || false
  ! lxc init --empty c1 -c raw.apparmor="/some/path rw," || false
  ! lxc init --empty c1 -c volatile.uuid="$(uuidgen)" || false

  # It's not possible to create privileged containers.
  ! lxc profile set default security.privileged=true || false
  ! lxc init --empty c1 -c security.privileged=true || false

  # It's possible to create non-isolated containers.
  lxc init --empty c1 -c security.idmap.isolated=false -d "${SMALL_ROOT_DISK}"

  # It's not possible to change low-level options
  ! lxc config set c1 "raw.idmap=both 0 0" || false
  ! lxc config set c1 raw.apparmor="/some/path rw," || false
  ! lxc config set c1 volatile.uuid="$(uuidgen)" || false

  # It's not possible to attach character devices.
  ! lxc profile device add default tty unix-char path=/dev/ttyS0 || false
  ! lxc config device add c1 tty unix-char path=/dev/ttyS0 || false

  # It's not possible to attach raw network devices.
  ! lxc profile device add default eth0 nic nictype=p2p || false

  # It's not possible to attach non-managed disk devices.
  ! lxc profile device add default testdir disk source="${TEST_DIR}" path=/mnt || false
  ! lxc config device add c1 testdir disk source="${TEST_DIR}" path=/mnt || false

  # It's possible to attach managed network devices.
  lxc profile device add default eth0 nic network="${netManaged}"

  # It's possible to attach disks backed by a pool.
  lxc config device add c1 data disk pool="${pool}" path=/mnt source="v-proj$$"

  # It's not possible to set restricted.containers.nic to 'block' because
  # there's an instance using the managed network.
  ! lxc project set local:p1 restricted.devices.nic=block || false

  # Relaxing restricted.containers.nic to 'allow' makes it possible to attach
  # raw network devices.
  lxc project set local:p1 restricted.devices.nic=allow
  lxc config device add c1 eth1 nic nictype=p2p

  # Relaxing restricted.containers.disk to 'allow' makes it possible to attach
  # non-managed disks.
  lxc project set local:p1 restricted.devices.disk=allow
  lxc config device add c1 testdir disk source="${TEST_DIR}" path=/foo

  # Relaxing restricted.containers.lowlevel to 'allow' makes it possible set
  # low-level keys.
  lxc project set local:p1 restricted.containers.lowlevel=allow
  lxc config set c1 "raw.idmap=both 0 0"
  lxc config set c1 raw.apparmor="/some/path rw,"

  lxc delete c1

  # Setting restricted.containers.disk to 'block' allows only the root disk
  # device.
  lxc project set local:p1 restricted.devices.disk=block
  ! lxc profile device add default data disk pool="${pool}" path=/mnt source="v-proj$$" || false

  restrictedDir="${TEST_DIR}/projects_restricted"
  mkdir "${restrictedDir}"
  tmpDir=$(mktemp -d -p "${TEST_DIR}" XXX)
  optDir=$(mktemp -d --tmpdir="${restrictedDir}")

  # Block unmanaged disk devices
  lxc project set local:p1 restricted.devices.disk=managed
  ! lxc profile device add default data disk path=/mnt source="${tmpDir}" || false

  # Allow unmanaged disk devices
  lxc project set local:p1 restricted.devices.disk=allow
  lxc profile device add default data disk path=/mnt source="${tmpDir}"
  lxc profile device remove default data

  # Path restrictions
  lxc project set local:p1 restricted.devices.disk.paths="${restrictedDir}"
  ! lxc profile device add default data disk path=/mnt source="${tmpDir}" || false
  lxc profile device add default data disk path=/mnt source="${optDir}"
  lxc profile device remove default data

  rm -r "${tmpDir}" "${optDir}" "${restrictedDir}"

  # Setting restricted.containers.nesting to 'allow' makes it possible to create
  # nested containers.
  lxc project set local:p1 restricted.containers.nesting=allow
  lxc init --empty c1 -c security.nesting=true -d "${SMALL_ROOT_DISK}"

  # It's not possible to set restricted.containers.nesting back to 'block',
  # because there's an instance with security.nesting=true.
  ! lxc project set local:p1 restricted.containers.nesting=block || false

  lxc delete c1

  # Setting restricted.containers.lowlevel to 'allow' makes it possible to set
  # low-level options.
  lxc project set local:p1 restricted.containers.lowlevel=allow
  lxc init --empty c1 -c "raw.idmap=both 0 0" -d "${SMALL_ROOT_DISK}"

  # It's not possible to set restricted.containers.lowlevel back to 'block',
  # because there's an instance with raw.idmap set.
  ! lxc project set local:p1 restricted.containers.lowlevel=block || false

  lxc delete c1

  # A snapshot must not be usable to smuggle forbidden low-level config past the
  # restriction. Take a snapshot while low-level keys are allowed, clear the key on
  # the live instance so the restriction can be re-enabled, then confirm the snapshot
  # cannot be restored (otherwise the restore would re-apply raw.idmap, bypassing
  # restricted.containers.lowlevel=block).
  lxc project set local:p1 restricted.containers.lowlevel=allow restricted.snapshots=allow
  lxc init --empty c1 -c "raw.idmap=both 0 0" -d "${SMALL_ROOT_DISK}"
  lxc snapshot c1 snap0
  lxc config unset c1 raw.idmap
  lxc project set local:p1 restricted.containers.lowlevel=block
  ! lxc restore c1 snap0 || false
  # The live instance must be left untouched by the rejected restore.
  [ "$(lxc config get c1 raw.idmap || echo fail)" = "" ]
  lxc delete c1
  lxc project set local:p1 restricted.containers.lowlevel="" restricted.snapshots=""

  # An instance (or one of its snapshots) created with a forbidden low-level key in an
  # unrestricted project must not be usable to bypass restricted.containers.lowlevel=block by
  # being moved into the restricted project. The move itself must validate the resulting
  # config, the same way direct config changes and snapshot restores already are, otherwise
  # simply starting the moved instance would apply the forbidden config without ever going
  # through a check.
  lxc --project p2 init --empty c1 -c "raw.idmap=both 0 0" -d "${SMALL_ROOT_DISK}"
  ! lxc --project p2 move c1 --target-project p1 || false
  # The instance must be left untouched in its original project.
  lxc --project p2 config get c1 raw.idmap | grep -wF "both 0 0"
  ! lxc --project p1 info c1 || false
  lxc --project p2 delete c1

  # A snapshot carrying the forbidden key must also be checked at move time, even when the
  # live instance's config no longer has the key set (e.g. it was unset after the snapshot
  # was taken).
  lxc --project p2 init --empty c1 -c "raw.idmap=both 0 0" -d "${SMALL_ROOT_DISK}"
  lxc --project p2 snapshot c1 snap0
  lxc --project p2 config unset c1 raw.idmap
  ! lxc --project p2 move c1 --target-project p1 || false
  ! lxc --project p1 info c1 || false
  lxc --project p2 delete c1

  # restricted.snapshots=block must also be enforced at move time: an instance carrying a
  # snapshot must not be movable into a project that disallows snapshots outright, even if
  # nothing about the snapshot's config violates restricted.containers.lowlevel.
  lxc project set local:p1 restricted.containers.lowlevel=allow restricted.snapshots=block
  lxc --project p2 init --empty c1 -d "${SMALL_ROOT_DISK}"
  lxc --project p2 snapshot c1 snap0
  ! lxc --project p2 move c1 --target-project p1 || false
  ! lxc --project p1 info c1 || false
  lxc --project p2 delete c1
  lxc project set local:p1 restricted.containers.lowlevel="" restricted.snapshots=""

  # Setting restricted.containers.privilege to 'allow' makes it possible to create
  # privileged containers.
  lxc project set local:p1 restricted.containers.privilege=allow
  lxc init --empty c1 -c security.privileged=true -d "${SMALL_ROOT_DISK}"

  # It's not possible to set restricted.containers.privilege back to
  # 'unprivileged', because there's an instance with security.privileged=true.
  ! lxc project set local:p1 restricted.containers.privilege=unprivileged || false

  # Test expected syscall interception behavior.
  ! lxc config set local:c1 security.syscalls.intercept.mknod=true || false
  lxc config set local:c1 security.syscalls.intercept.mknod=false
  lxc project set local:p1 restricted.containers.interception=block
  ! lxc config set local:c1 security.syscalls.intercept.mknod=true || false
  lxc project set local:p1 restricted.containers.interception=allow
  lxc config set local:c1 security.syscalls.intercept.mknod=true
  lxc config set local:c1 security.syscalls.intercept.mount=true
  ! lxc config set local:c1 security.syscalls.intercept.mount.allow=ext4 || false

  lxc delete c1

  sub_test "restricted.containers.privilege=isolated cannot be bypassed by omitting security.idmap.isolated"
  lxc project set local:p1 restricted.containers.privilege=isolated

  # Omitting security.idmap.isolated must be rejected (it defaults to non-isolated).
  ! lxc init --empty c1 -d "${SMALL_ROOT_DISK}" || false

  # Explicitly setting security.idmap.isolated=false must be rejected.
  ! lxc init --empty c1 -c security.idmap.isolated=false -d "${SMALL_ROOT_DISK}" || false

  # Explicitly setting security.idmap.isolated="" must be rejected.
  ! lxc init --empty c1 -c security.idmap.isolated="" -d "${SMALL_ROOT_DISK}" || false

  # Only isolated containers are allowed.
  lxc init --empty c1 -c security.idmap.isolated=true -d "${SMALL_ROOT_DISK}"
  lxc delete c1

  # Reset the restriction.
  lxc project set local:p1 restricted.containers.privilege=unprivileged

  # It is not possible to use forbidden VM low-level options (raw.apparmor, raw.qemu.conf)
  # when restricted.virtual-machines.lowlevel is blocked.
  ! lxc init --vm --empty v1 -c raw.apparmor="/some/path rw," -d "${SMALL_ROOT_DISK}" || false
  ! lxc init --vm --empty v1 -c "raw.qemu.conf=[chardev \"test\"]\nbackend = \"socket\"\npath = \"/tmp/test.sock\"" -d "${SMALL_ROOT_DISK}" || false
  ! lxc init --vm --empty v1 -c raw.qemu="test" -d "${SMALL_ROOT_DISK}" || false

  # It is also not possible to set these on an existing VM.
  lxc init --vm --empty v1 -d "${SMALL_ROOT_DISK}"
  ! lxc config set v1 raw.apparmor="/some/path rw," || false
  ! lxc config set v1 "raw.qemu.conf=[chardev \"test\"]\nbackend = \"socket\"\npath = \"/tmp/test.sock\"" || false
  ! lxc config set v1 raw.qemu="test" || false

  # Relaxing restricted.virtual-machines.lowlevel to 'allow' makes it possible to set VM low-level keys.
  lxc project set local:p1 restricted.virtual-machines.lowlevel=allow
  lxc config set v1 raw.apparmor="/some/path rw,"
  lxc config set v1 "raw.qemu.conf=[chardev \"test\"]\nbackend = \"socket\"\npath = \"/tmp/test.sock\""
  lxc config set v1 raw.qemu="test"

  # It is not possible to set restricted.virtual-machines.lowlevel back to 'block',
  # because there's an instance (v1) with forbidden VM low-level options still set.
  ! lxc project set local:p1 restricted.virtual-machines.lowlevel=block || false

  # Remove lowlevel VM options from the instance and try blocking again.
  lxc config unset v1 raw.apparmor
  lxc config unset v1 raw.qemu.conf
  lxc config unset v1 raw.qemu
  lxc project set local:p1 restricted.virtual-machines.lowlevel=block

  lxc delete v1

  echo "==> Check that restricted.* options are not checked during project update if restricted=false."

  echo "==> Set project restricted=false."
  lxc project set local:p1 restricted=false
  echo "==> Set project restricted.virtual-machines.lowlevel=block."
  lxc project set local:p1 restricted.virtual-machines.lowlevel=block

  echo "==> Create an instance and mount a disk device to it with io.threads=4."
  lxc init --vm --empty v1 -d "${SMALL_ROOT_DISK}"
  # Device is allowed to use `io.threads` despite `restricted.virtual-machines.lowlevel=block` because `restricted!=true`.
  lxc config device add v1 foo disk source=/mnt path=/mnt io.threads=4

  echo "==> Check that project update succeeds."
  lxc project set local:p1 restricted.virtual-machines.lowlevel=allow

  echo "==> Clean up the instance."
  lxc delete v1

  lxc profile device remove local:default root
  lxc project switch default || true
  lxc remote switch local
  lxc project switch default
  lxc project delete p1
  lxc project delete p2

  lxc network delete "${netManaged}"
  lxc storage volume delete "${pool}" "v-proj$$"
  rm -rf "${restrictedDir}"
}

# Test project state api
test_projects_usage() {
  # Set configuration on the default project
  lxc project create test-usage \
    -c limits.cpu=5 \
    -c limits.memory=1GiB \
    -c limits.disk=10GiB \
    -c limits.networks=3 \
    -c limits.processes=40

  # Create a profile defining resource allocations
  lxc profile show default --project default | lxc profile edit default --project test-usage
  lxc profile set default --project test-usage \
    limits.cpu=1 \
    limits.memory=512MiB \
    limits.processes=20
  lxc profile device set default root size=48MiB --project test-usage

  # Spin up a container
  lxc init --empty c1 --project test-usage
  lxc project info test-usage

  # Check usage output
  local EXPECTED_OUTPUT="CONTAINERS,UNLIMITED,1
CPU,5,1
DISK,10.00GiB,48.00MiB
INSTANCES,UNLIMITED,1
MEMORY,1.00GiB,512.00MiB
NETWORKS,3,0
PROCESSES,40,20
VIRTUAL-MACHINES,UNLIMITED,0"

  local USAGE
  USAGE="$(lxc project info test-usage --format csv)"
  if [ "${USAGE}" != "${EXPECTED_OUTPUT}" ]; then
    echo "Project usage output does not match expected output."
    echo "Expected:"
    echo "${EXPECTED_OUTPUT}"
    echo "Got:"
    echo "${USAGE}"
    false
  fi

  lxc delete c1 --project test-usage
  lxc project delete test-usage
}

test_projects_yaml() {
  lxc project create test-project-yaml <<EOF
config:
  limits.cpu: 2
  limits.memory: 2048MiB
description: Test project using YAML
EOF

  lxc profile show default --project default | lxc profile edit default --project test-project-yaml
  lxc profile set default --project test-project-yaml \
    limits.cpu=1 \
    limits.memory=512MiB

  lxc init --empty c1 --project test-project-yaml -d "${SMALL_ROOT_DISK}"
  lxc init --empty c2 --project test-project-yaml -d "${SMALL_ROOT_DISK}"
  ! lxc init --empty c3 --project test-project-yaml || false # Should fail due to the project limits.cpu=2 (here we would have 3 containers with 1 CPU each)

  lxc delete c1 c2 --project test-project-yaml

  lxc project delete test-project-yaml
}

# Test project operations with an uninitialized LXD.
test_projects_before_init() {
  LXD_INIT_DIR=$(mktemp -d -p "${TEST_DIR}" XXX)
  spawn_lxd "${LXD_INIT_DIR}" false

  # Check if projects can be created and modified without any pre-existing storage pools.
  LXD_DIR=${LXD_INIT_DIR} lxc project create foo --config user.foo=bar
  [ "$(LXD_DIR=${LXD_INIT_DIR} lxc project get foo user.foo)" = "bar" ]

  kill_lxd "${LXD_INIT_DIR}"
}

test_projects_images_volume() {
  # Do not depend on previous test deleting the testimage as it is often
  # left behind to avoid the overhead of re-importing it
  if lxc image alias list testimage | grep -wF "testimage"; then
      lxc image delete testimage
  fi

  pool="lxdtest-$(basename "${LXD_DIR}")"
  lxc storage volume create "${pool}" vol

  # Can't be set on non-existing projects
  ! lxc config set storage.project.foo.images_volume="${pool}/vol" || false

  lxc project create foo

  lxd_backend=$(storage_backend "$LXD_DIR")
  if [ "${lxd_backend}" = "ceph" ]; then
    # This won't work on ceph because it's not a multi-node storage
    ! lxc config set storage.project.foo.images_volume="${pool}/vol" || false
    # Clean up
    lxc project delete foo
    lxc storage volume delete "${pool}" vol
    return
  fi

  # Check that projects without images can't have dedicated images storage
  lxc project set foo features.images=false
  ! lxc config set storage.project.foo.images_volume="${pool}/vol" || false
  lxc project set foo features.images=true

  lxc config set storage.project.foo.images_volume="${pool}/vol"

  # It should be possible to change the setting on empty projects
  lxc config unset storage.project.foo.images_volume
  lxc config set storage.project.foo.images_volume="${pool}/vol"

  # Import an image into the project and grab its fingerprint
  lxc project switch foo
  ensure_import_testimage
  fingerprint="$(lxc image list -f csv -c F testimage)"
  lxc project switch default

  # The image should not exist in the default storage, only in the project images volume
  [ ! -e "${LXD_DIR}/images/${fingerprint}" ]
  [ -z "$(ls -A "${LXD_DIR}/images" || echo fail)" ]
  [ -f "${LXD_DIR}/storage-pools/${pool}/custom/default_vol/images/${fingerprint}" ]

  # It should not be possible to change the setting on non-empty projects
  ! lxc config unset storage.project.foo.images_volume || false

  # It should be possible to share the volume among multiple projects
  lxc project create foo2
  lxc config set storage.project.foo2.images_volume="${pool}/vol"
  [ "$(lxc config get storage.project.foo2.images_volume)" = "${pool}/vol" ]
  lxc project switch foo2
  ensure_import_testimage
  lxc image delete testimage
  lxc project switch default
  lxc project delete foo2

  # Removal of the project should clear the setting too
  [ "$(lxc config get storage.project.foo2.images_volume || echo fail)" = "" ]

  # Import the image in the default project and storage, and ensure it's gone after removal
  ensure_import_testimage
  [ -e "${LXD_DIR}/images/${fingerprint}" ]
  lxc image delete testimage
  [ ! -e "${LXD_DIR}/images/${fingerprint}" ]
  [ -z "$(ls -A "${LXD_DIR}/images" || echo fail)" ]

  # It should not be possible to move daemon storage to the same volume
  ! lxc config set storage.images_volume="${pool}/vol" || false

  # Create a container in the project
  lxc init --project foo --storage "${pool}" testimage c1 -d "${SMALL_ROOT_DISK}"

  # Delete the container
  lxc delete --project foo c1

  # Delete the image
  lxc image delete --project foo testimage
  [ -z "$(ls -A "${LXD_DIR}/storage-pools/${pool}/custom/default_vol/images" || echo fail)" ]

  # Clean up
  lxc project delete foo
  lxc storage volume delete "${pool}" vol
}

test_projects_backups_volume() {
  pool="lxdtest-$(basename "${LXD_DIR}")"
  lxc storage volume create "${pool}" vol

  # Can't be set on non-existing projects
  ! lxc config set storage.project.foo.backups_volume="${pool}/vol" || false

  lxc project create foo

  lxd_backend=$(storage_backend "$LXD_DIR")
  if [ "${lxd_backend}" = "ceph" ]; then
    # This won't work on ceph because it's not a multi-node storage
    ! lxc config set storage.project.foo.backups_volume="${pool}/vol" || false
    # Clean up
    lxc project delete foo
    lxc storage volume delete "${pool}" vol
    return
  fi

  # Create test project sharing the storage for images and backups
  lxc config set storage.project.foo.images_volume="${pool}/vol"
  lxc config set storage.project.foo.backups_volume="${pool}/vol"

  # It should be possible to change the setting on empty projects
  lxc config unset storage.project.foo.backups_volume
  lxc config set storage.project.foo.backups_volume="${pool}/vol"

  # It should not be possible to move daemon storage to the same volume
  ! lxc config set storage.backups_volume="${pool}/vol" || false

  # Import an image into the project
  lxc project switch foo

  # Create a container in the project
  lxc init --storage "${pool}" --empty c1 -d "${SMALL_ROOT_DISK}"

  # Take the backup
  lxc query -X POST --wait -d '{"name":"bak"}' "/1.0/instances/c1/backups?project=foo"

  # Make sure the backup does not exist in the default storage
  [ -d "${LXD_DIR}/backups/instances" ]
  [ -z "$(ls -A "${LXD_DIR}/backups/instances" || echo fail)" ]

  # Make sure the backup does exist in the dedicated pool
  [ -d "${LXD_DIR}/storage-pools/${pool}/custom/default_vol/backups/instances" ]
  [ -d "${LXD_DIR}/storage-pools/${pool}/custom/default_vol/backups/instances/foo_c1" ]
  [ -f "${LXD_DIR}/storage-pools/${pool}/custom/default_vol/backups/instances/foo_c1/bak" ]

  # Delete the container
  lxc delete c1

  # Ensure the backup is gone
  [ -d "${LXD_DIR}/storage-pools/${pool}/custom/default_vol/backups/instances" ]
  [ -z "$(ls -A "${LXD_DIR}/storage-pools/${pool}/custom/default_vol/backups/instances" || echo fail)" ]

  # Clean up
  lxc project switch default
  lxc project delete foo
  lxc storage volume delete "${pool}" vol
}

test_projects_force_delete() {
  pool="lxdtest-$(basename "${LXD_DIR}")"
  lxd_backend=$(storage_backend "$LXD_DIR")

  if [ "${lxd_backend}" = "ceph" ] && [ -n "${LXD_CEPH_CEPHOBJECT_RADOSGW:-}" ]; then
    create_object_storage_pool s3
  fi

  echo "Capture baseline state before creating project."
  VOLUMES_BEFORE="$(lxc storage volume list "${pool}" -f csv --all-projects)"
  if [ "${lxd_backend}" = "ceph" ] && [ -n "${LXD_CEPH_CEPHOBJECT_RADOSGW:-}" ]; then
    BUCKETS_BEFORE="$(lxc storage bucket list s3 -f csv --all-projects)"
  fi
  NETWORKS_BEFORE="$(lxc network list -f csv --all-projects)"
  ACLS_BEFORE="$(lxc network acl list -f csv --all-projects)"
  ZONES_BEFORE="$(lxc network zone list -f csv --all-projects)"
  PROFILES_BEFORE="$(lxc profile list -f csv --all-projects)"
  IMAGES_BEFORE="$(lxc image list -f csv --all-projects)"
  INSTANCES_BEFORE="$(lxc list -f csv --all-projects)"

  echo "Create project with all features enabled."
  lxc project create foo -c features.networks=true -c features.networks.zones=true -c features.images=true -c features.profiles=true -c features.storage.volumes=true -c features.storage.buckets=true

  echo "Create storage volume in project."
  lxc storage volume create "${pool}" custom/vol1 --project foo

  if [ "${lxd_backend}" = "ceph" ] && [ -n "${LXD_CEPH_CEPHOBJECT_RADOSGW:-}" ]; then
    echo "Create storage bucket in project."
    lxc storage bucket create s3 bucket1 --project foo
  fi

  echo "Create network ACL in project."
  lxc network acl create acl1 --project foo

  echo "Create network zone in project."
  lxc network zone create zone1 --project foo

  echo "Create profile in project."
  lxc profile create profile1 --project foo

  echo "Add image to project."
  ensure_import_testimage foo

  uplink_network="uplink$$"
  if ovn_enabled; then
    echo "Create OVN uplink network."
    setup_ovn

    # Cleanup any leftover from previous run
    ip link delete dummy0 || true

    echo "Create a dummy physical network for use as an uplink."
    ip link add dummy0 type dummy
    lxc network create "${uplink_network}" --type=physical parent=dummy0

    echo "Set OVN ranges."
    lxc network set "${uplink_network}" ipv4.ovn.ranges=192.0.2.100-192.0.2.254 ipv6.ovn.ranges=2001:db8:1:2::100-2001:db8:1:2::254

    echo "Set IP routes that include OVN ranges."
    lxc network set "${uplink_network}" ipv4.routes=192.0.2.0/24 ipv6.routes=2001:db8:1:2::/64

    echo "Create OVN network in project."
    lxc network create foonet --type ovn --project foo network="${uplink_network}" ipv4.address=192.0.2.1/24 ipv6.address=2001:db8:1:2::1/64

    echo "Add NIC to profile in project."
    lxc profile edit profile1 --project foo << EOF
config: {}
description: ""
devices:
  eth1:
    name: eth1
    network: foonet
    type: nic
name: default
used_by:
EOF
  fi

  echo "Check that regular delete fails on non-empty project."
  ! lxc project delete foo || false

  echo "Check force delete of non-existent project."
  ! lxc project delete nonexistent --force || false

  echo "Check force delete of default project fails."
  ! lxc project delete default --force || false

  echo "Create and start instance."
  lxc launch testimage c1 --project foo -s "${pool}" -p profile1

  echo "Create and start instance with \"security.protection.delete\" set."
  lxc launch testimage c2 --project foo -s "${pool}" -p profile1 -c security.protection.delete=true

  echo "Check force delete project fails with instance that has \"security.protection.delete\" set."
  ! lxc project delete foo --force || false

  echo "Unset \"security.protection.delete\" on instance."
  lxc config unset c2 security.protection.delete --project foo

  echo "Force delete project."
  lxc project delete foo --force

  echo "Check project is deleted."
  ! lxc project show foo || false

  echo "Clean up OVN parent network."
  if ovn_enabled; then
    lxc network delete "${uplink_network}"
    ip link delete dummy0
    unset_ovn_configuration
  fi

  echo "Verify all entities were cleaned up by comparing before/after state."
  VOLUMES_AFTER="$(lxc storage volume list "${pool}" -f csv --all-projects)"
  NETWORKS_AFTER="$(lxc network list -f csv --all-projects)"
  ACLS_AFTER="$(lxc network acl list -f csv --all-projects)"
  ZONES_AFTER="$(lxc network zone list -f csv --all-projects)"
  PROFILES_AFTER="$(lxc profile list -f csv --all-projects)"
  IMAGES_AFTER="$(lxc image list -f csv --all-projects)"
  INSTANCES_AFTER="$(lxc list -f csv --all-projects)"

  [ "${VOLUMES_BEFORE}" = "${VOLUMES_AFTER}" ]
  if [ "${lxd_backend}" = "ceph" ] && [ -n "${LXD_CEPH_CEPHOBJECT_RADOSGW:-}" ]; then
    BUCKETS_AFTER="$(lxc storage bucket list s3 -f csv --all-projects)"
    [ "${BUCKETS_BEFORE}" = "${BUCKETS_AFTER}" ]
    echo "Clean up object storage pool."
    delete_object_storage_pool s3
  fi
  [ "${NETWORKS_BEFORE}" = "${NETWORKS_AFTER}" ]
  [ "${ACLS_BEFORE}" = "${ACLS_AFTER}" ]
  [ "${ZONES_BEFORE}" = "${ZONES_AFTER}" ]
  [ "${PROFILES_BEFORE}" = "${PROFILES_AFTER}" ]
  [ "${IMAGES_BEFORE}" = "${IMAGES_AFTER}" ]
  [ "${INSTANCES_BEFORE}" = "${INSTANCES_AFTER}" ]
}

test_certificate_project_restrictions() {
  echo "Testing certificate project restrictions validation."

  echo "Create a test project."
  lxc project create test-cert-project

  echo "Test 1: Verify that --projects without --restricted fails."
  ! lxc config trust add --name test-fail --projects test-cert-project || false

  echo "Test 2: Verify that --projects with --restricted succeeds."
  trust_token1="$(lxc config trust add --name test-success --projects test-cert-project --restricted --quiet)"

  echo "Verify the certificate was created with the correct settings."
  LXD_CONF_TEST1=$(mktemp -d -p "${TEST_DIR}" XXX)
  LXD_CONF="${LXD_CONF_TEST1}" gen_cert_and_key "client1"
  LXD_CONF="${LXD_CONF_TEST1}" lxc remote add test-restricted "${trust_token1}"

  # The restricted client should only see the test-cert-project project.
  fingerprint1="$(cert_fingerprint "${LXD_CONF_TEST1}/client.crt")"
  cert_info="$(lxc config trust show "${fingerprint1}")"

  # Verify restricted is true.
  echo "${cert_info}" | grep -xF "restricted: true"

  # Verify projects list contains test-cert-project.
  echo "${cert_info}" | grep -xF -- "- test-cert-project"

  echo "Test 3: Verify that --restricted without --projects succeeds but warns."
  # This should succeed but the certificate will have no project access.

  # Create temporary files for stdout and stderr.
  temp_stdout=$(mktemp)
  temp_stderr=$(mktemp)

  # Run command, redirecting stdout and stderr separately.
  lxc config trust add --name test-no-projects --restricted >"$temp_stdout" 2>"$temp_stderr"

  # Read the outputs.
  # Extract just the token from stdout, it's on the last line.
  trust_token2="$(tail -n1 "${temp_stdout}")"

  # Now verify the warning is in stderr.
  grep -F "Certificate is restricted but no projects specified." "${temp_stderr}"

  # Clean up temp files.
  rm -f "$temp_stdout" "$temp_stderr"

  LXD_CONF_TEST2=$(mktemp -d -p "${TEST_DIR}" XXX)
  LXD_CONF="${LXD_CONF_TEST2}" gen_cert_and_key "client2"

  # Use the extracted token.
  LXD_CONF="${LXD_CONF_TEST2}" lxc remote add test-restricted-empty "${trust_token2}"

  fingerprint2="$(cert_fingerprint "${LXD_CONF_TEST2}/client.crt")"
  cert_info2="$(lxc config trust show "${fingerprint2}")"

  # Verify restricted is true.
  echo "${cert_info2}" | grep -xF "restricted: true"

  # Verify projects list is empty.
  echo "${cert_info2}" | grep -xF "projects: []"

  echo "Test 4: Verify that updating a certificate with projects requires restricted."
  # Create an unrestricted certificate first.
  LXD_CONF_TEST3=$(mktemp -d -p "${TEST_DIR}" XXX)
  LXD_CONF="${LXD_CONF_TEST3}" gen_cert_and_key "client3"
  trust_token3="$(lxc config trust add --name test-update --quiet)"
  LXD_CONF="${LXD_CONF_TEST3}" lxc remote add test-unrestricted "${trust_token3}"

  fingerprint3="$(cert_fingerprint "${LXD_CONF_TEST3}/client.crt")"

  echo "Try to update it with projects but without restricted, should fail."
  ! lxc query -X PATCH -d '{"projects": ["test-cert-project"], "restricted": false}' "/1.0/certificates/${fingerprint3}" || false

  echo "Update it with both projects and restricted, should succeed."
  lxc query -X PATCH -d '{"projects": ["test-cert-project"], "restricted": true}' "/1.0/certificates/${fingerprint3}"

  # Verify the update
  cert_info3="$(lxc config trust show "${fingerprint3}")"
  echo "${cert_info3}" | grep -xF "restricted: true"
  echo "${cert_info3}" | grep -xF -- "- test-cert-project"

  echo "Test 5: Verify token creation with projects requires restricted."

  echo "Test 5.1: Create token with projects but without restricted, should fail."
  ! lxc config trust add --name test-token-fail --projects test-cert-project || false

  echo "Test 5.2: Create token with both projects and restricted, should succeed."
  lxc config trust add --name test-token-success --projects test-cert-project --restricted

  echo "Test 5.3: Create regular certificate with projects but without restricted, should fail."
  LXD_CONF_TEST4=$(mktemp -d -p "${TEST_DIR}" XXX)
  LXD_CONF="${LXD_CONF_TEST4}" gen_cert_and_key "client4"
  ! lxc config trust add --name test-cert-fail --projects test-cert-project "${LXD_CONF_TEST4}/client.crt" || false
  rm -rf "${LXD_CONF_TEST4}"

  echo "Cleanup"
  lxc config trust remove "${fingerprint1}"
  lxc config trust remove "${fingerprint2}"
  lxc config trust remove "${fingerprint3}"
  rm -rf "${LXD_CONF_TEST1}" "${LXD_CONF_TEST2}" "${LXD_CONF_TEST3}"
  lxc project delete test-cert-project
}
