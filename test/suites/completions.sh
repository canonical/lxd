complete() {
    # Using ${_LXC} to avoid using the lxc function as it adds other arguments (like the --verbose flag).

    # Run the completion and remove the last line (the directive), then sort and convert to csv.
    "${_LXC}" __complete "${@}" 2>/dev/null | head -n -1 | sort | paste -sd,
}

completion_directive() {
    # Using ${_LXC} to avoid using the lxc function as it adds other arguments (like the --verbose flag).

    # Run the completion and get the last line (the directive).
    "${_LXC}" __complete "${@}" 2>/dev/null | tail -n 1
}

test_completions() {
    if [ "${LXD_VM_TESTS}" = "0" ]; then
        export TEST_UNMET_REQUIREMENT="expected completions include the ubuntu-vm image, which requires VM tests"
        return 0
    fi

    ensure_import_testimage
    ensure_import_ubuntu_vm_image
    ensure_has_localhost_remote "${LXD_ADDR}"

    echo "==> Checking completions for lxc commands..."

    echo '  remote'
    [ "$(complete remote remove '')" = 'localhost' ] # Only non-static remotes may be removed
    [ "$(complete remote remove u || echo fail)" = '' ]
    [ "$(complete remote remove l)" = 'localhost' ]
    [ "$(complete remote rename '')" = 'localhost' ] # Only non-static remotes may be renamed
    [ "$(complete remote rename l)" = 'localhost' ]
    [ "$(complete remote set-url '')" = 'localhost' ] # Only URLs of non-static remotes may be changed
    [ "$(complete remote set-url l)" = 'localhost' ]
    [ "$(complete remote switch '')" = 'localhost' ] # Only private remotes suggested
    [ "$(complete remote switch u || echo fail)" = '' ]
    [ "$(complete image list '')" = 'images:,localhost:,ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu:' ] # Image list should show all remotes except the default
    [ "$(complete image list i)" = 'images:' ]
    [ "$(complete list '')" = 'localhost:' ] # Instance list should show only instance server remotes and not the default
    [ "$(complete list l)" = 'localhost:' ]
    lxc remote switch localhost
    [ "$(complete remote remove '' || echo fail)" = '' ] # Can't remove current remote or any static remotes, so no valid suggestions
    [ "$(complete remote rename '')" = 'localhost' ] # Only non-static remotes may be renamed
    [ "$(complete remote set-url '')" = 'localhost' ] # Only URLs of non-static remotes may be changed
    [ "$(complete remote set-url l)" = 'localhost' ]
    [ "$(complete remote switch '')" = 'local' ] # Only private remotes suggested
    [ "$(complete remote switch u || echo fail)" = '' ]
    [ "$(complete image list '')" = 'images:,local:,ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu:' ] # Image list should show all remotes except the default
    [ "$(complete image list i)" = 'images:' ]
    [ "$(complete list '')" = 'local:' ] # Instance list should show only instance server remotes and not the default
    [ "$(complete list l)" = 'local:' ]
    lxc remote switch local

    echo '  top level (instance) commands'
    lxc init --empty c1
    lxc launch testimage c2
    lxc snapshot c1
    [ "$(complete console '')" = 'c1,c2,localhost:' ] # Console should show only instance server remotes and not the default
    [ "$(complete console l)" = 'localhost:' ]
    [ "$(complete console c)" = 'c1,c2' ]
    [ "$(complete console localhost:c)" = 'localhost:c1,localhost:c2' ]
    [ "$(complete copy '')" = 'c1,c2,localhost:' ] # Copy should show only instance server remotes and not the default
    [ "$(complete copy l)" = 'localhost:' ]
    [ "$(complete copy c)" = 'c1,c2' ]
    [ "$(complete copy localhost:c)" = 'localhost:c1,localhost:c2' ]
    [ "$(complete delete '')" = 'c1,localhost:' ] # Delete should show only instance server remotes and not the default, c2 should not be shown as it is not running
    [ "$(complete delete l)" = 'localhost:' ]
    [ "$(complete delete c)" = 'c1' ]
    [ "$(complete delete --force '')" = 'c1,c2,localhost:' ] # Delete should show only instance server remotes and not the default, c2 should be shown as the --force flag was passed
    [ "$(complete delete --force l)" = 'localhost:' ]
    [ "$(complete delete --force c)" = 'c1,c2' ]
    [ "$(complete delete --force localhost:c)" = 'localhost:c1,localhost:c2' ]
    [ "$(complete exec '')" = 'c2,localhost:' ] # Exec should show only instance server remotes and not the default, c1 should not be shown because it is not running.
    [ "$(complete exec l)" = 'localhost:' ]
    [ "$(complete exec c)" = 'c2' ]
    [ "$(complete exec localhost:c)" = 'localhost:c2' ]
    [ "$(complete export '')" = 'c1,c2,localhost:' ] # Export should show only instance server remotes and not the default
    [ "$(complete export l)" = 'localhost:' ]
    [ "$(complete export c)" = 'c1,c2' ]

    (
      import_wd=$(mktemp -d -p "${TEST_DIR}" XXX)
      cd "${import_wd}" || return 1
      mkdir foo
      touch bar.txt fizz.tar buzz.tar.gz bazz.tar.xz
      [ "$(complete import '')" = 'bazz.tar.xz,buzz.tar.gz,foo/,localhost:' ] # Correct file extensions, directories, and non-default remotes
      [ "$(complete import localhost: '')" = 'bazz.tar.xz,buzz.tar.gz,foo/' ]

      # Files and directories containing unsafe characters are omitted.
      mkdir 'unsafe dir' 'unsafe;dir'
      # shellcheck disable=SC2016 # Expansion characters are intentionally literal.
      touch 'unsafe file.tar.gz' 'unsafe$file.tar.gz' 'unsafe`file`.tar.gz' "unsafe'file.tar.gz" 'unsafe"file.tar.gz' 'unsafe*file.tar.gz' 'unsafe\file.tar.gz' 'unsafe,file.tar.gz' $'unsafe\nfile.tar.gz' $'unsafe\x01file.tar.gz'
      [ "$(complete import '')" = 'bazz.tar.xz,buzz.tar.gz,foo/,localhost:' ]
      [ "$(complete import unsafe || echo fail)" = '' ]
      rm -rf "${import_wd}"
    )

    [ "$(complete info '')" = 'c1,c2,localhost:' ] # Info should show only instance server remotes and not the default
    [ "$(complete info l)" = 'localhost:' ]
    [ "$(complete info c)" = 'c1,c2' ]
    [ "$(complete init '')" = "images:,localhost:,testimage,ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:" ] # Init should show images from the default remote, and all image remotes
    [ "$(complete init l)" = 'localhost:' ]
    [ "$(complete launch '')" = "images:,localhost:,testimage,ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:" ] # Launch should show images from the default remote, and all image remotes
    [ "$(complete launch l)" = 'localhost:' ]
    [ "$(complete init testimage '')" = "localhost:" ] # Second argument to init should show only instance remotes
    [ "$(complete init testimage l)" = 'localhost:' ]
    [ "$(complete launch testimage '')" = "localhost:" ] # Second argument to launch should show only instance remotes
    [ "$(complete launch testimage l)" = 'localhost:' ]
    [ "$(complete monitor '')" = 'localhost:' ] # Monitor should show only instance server remotes and not the default
    [ "$(complete monitor l)" = 'localhost:' ]
    [ "$(complete move '')" = 'c1,c2,localhost:' ] # Move should show only instance server remotes and not the default
    [ "$(complete move l)" = 'localhost:' ]
    [ "$(complete move c)" = 'c1,c2' ]
    [ "$(complete pause '')" = 'c2,localhost:' ] # Only c2 running
    [ "$(complete publish '')" = 'c1,c2,localhost:' ]
    [ "$(complete publish l)" = 'localhost:' ]
    [ "$(complete publish c)" = 'c1,c2' ]
    [ "$(complete publish c1/s)" = 'c1/snap0' ]
    [ "$(complete publish c1/)" = 'c1/snap0' ]
    [ "$(complete rebuild '')" = "images:,localhost:,testimage,ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:" ]
    [ "$(complete rebuild u)" = "ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:" ]
    [ "$(complete rebuild testimage '')" = 'c1,c2,localhost:' ]
    [ "$(complete rebuild testimage l)" = 'localhost:' ]
    [ "$(complete rebuild testimage c)" = 'c1,c2' ]
    [ "$(complete rename '')" = 'c1,c2,localhost:' ]
    [ "$(complete rename l)" = 'localhost:' ]
    [ "$(complete rename c)" = 'c1,c2' ]
    [ "$(complete rename c1/)" = 'c1/snap0' ]
    [ "$(complete restore '')" = 'c1,c2,localhost:' ]
    [ "$(complete restore c)" = 'c1,c2' ]
    [ "$(complete restore l)" = 'localhost:' ]
    [ "$(complete restore c1 '')" = 'snap0' ]
    [ "$(complete restore c2 '' || echo fail)" = '' ]
    [ "$(complete snapshot '')" = 'c1,c2,localhost:' ]
    [ "$(complete snapshot l)" = 'localhost:' ]
    [ "$(complete snapshot c)" = 'c1,c2' ]
    [ "$(complete start '')" = 'c1,localhost:' ] # Only c1 not running
    [ "$(complete stop '')" = 'c2,localhost:' ] # Only c2 running

    echo '  file'
    [ "$(complete file create '')" = 'c1/,c2/,localhost:' ]
    [ "$(complete file delete '')" = 'c1/,c2/,localhost:' ]
    [ "$(complete file edit '')" = 'c1/,c2/,localhost:' ]
    [ "$(complete file mount '')" = 'c1/,c2/,localhost:' ]
    [ "$(completion_directive file mount c1 '')" = ':0' ] # Default directive for local files.
    [ "$(complete file pull '')" = 'c1/,c2/,localhost:' ]
    (
      file_wd=$(mktemp -d -p "${TEST_DIR}" XXX)
      cd "${file_wd}" || return 1
      mkdir foo
      touch bar.txt
      [ "$(complete file pull c1/foo '')" = 'bar.txt,c1/,c2/,foo/,localhost:' ]
      [ "$(complete file pull c1/foo c2/foo '')" = 'bar.txt,c1/,c2/,foo/,localhost:' ]
      [ "$(completion_directive file push '')" = ':0' ] # Default directive for local files.
      [ "$(complete file push foo '')" = "bar.txt,c1/,c2/,foo/,localhost:" ]
      rm -rf "${file_wd}"
    )

    echo '  config'
    [ "$(complete config show '')" = 'c1,c2,localhost:' ]
    [ "$(complete config set '')" = 'acme.,backups.,c1,c2,cluster.,core.,images.,instances.,localhost:,loki.,network.,oidc.,storage.,user.' ]
    [ "$(complete config set n)" = 'network.' ]
    [ "$(complete config set c)" = 'c1,c2,cluster.,core.' ]
    [ "$(complete config set l)" = 'localhost:,loki.' ]
    [ "$(complete config set c1 '')" = 'boot.,cloud-init.,cluster.,environment.,limits.,linux.,migration.,placement.,raw.,security.,snapshots.,ubuntu_pro.,user.' ]
    [ "$(complete config set c1 l)" = 'limits.,linux.' ]
    [ "$(complete config set localhost:c1 '')" = 'boot.,cloud-init.,cluster.,environment.,limits.,linux.,migration.,placement.,raw.,security.,snapshots.,ubuntu_pro.,user.' ]
    [ "$(complete config set c1 limits.)" = 'limits.cpu.,limits.cpu=,limits.disk.,limits.hugepages.,limits.kernel.,limits.memory.,limits.memory=,limits.processes=' ]
    [ "$(complete config set c1 migration.)" = 'migration.incremental.' ] # No .stateful because c1 is not a VM.
    [ "$(complete config get '')" = 'acme.,backups.,c1,c2,cluster.,core.,images.,instances.,localhost:,loki.,network.,oidc.,storage.,user.' ]
    [ "$(complete config get n)" = 'network.' ]
    [ "$(complete config get c)" = 'c1,c2,cluster.,core.' ]
    [ "$(complete config get l)" = 'localhost:,loki.' ]
    [ "$(complete config get c1 '')" = 'boot.,cloud-init.,cluster.,environment.,limits.,linux.,migration.,placement.,raw.,security.,snapshots.,ubuntu_pro.,user.' ]
    [ "$(complete config get c1 l)" = 'limits.,linux.' ]
    [ "$(complete config get localhost:c1 '')" = 'boot.,cloud-init.,cluster.,environment.,limits.,linux.,migration.,placement.,raw.,security.,snapshots.,ubuntu_pro.,user.' ]
    [ "$(complete config get c1 limits.)" = 'limits.cpu,limits.cpu.,limits.disk.,limits.hugepages.,limits.kernel.,limits.memory,limits.memory.,limits.processes' ]
    lxc config set user.foo=bar
    [ "$(complete config unset '')" = 'c1,c2,core.https_address,localhost:,user.foo' ]
    [ "$(complete config unset c)" = 'c1,c2,core.https_address' ]
    [ "$(complete config unset l)" = 'localhost:' ]
    [ "$(complete config unset localhost: '')" = 'core.https_address,user.foo' ]
    [ "$(complete config unset localhost:c)" = 'localhost:c1,localhost:c2' ]
    [ "$(complete config unset localhost: c)" = 'core.https_address' ]
    [ "$(complete config unset c1 '' || echo fail)" = '' ]
    lxc config set c1 user.foo=bar
    [ "$(complete config unset c1 '')" = 'user.foo' ]
    [ "$(complete config unset localhost:c1 '')" = 'user.foo' ]
    lxc config unset c1 user.foo
    lxc config unset user.foo

    echo '  config device'
    [ "$(complete config device add '')" = 'c1,c2,localhost:' ]
    [ "$(complete config device add c)" = 'c1,c2' ]
    [ "$(complete config device add l)" = 'localhost:' ]
    [ "$(complete config device add localhost:)" = 'localhost:c1,localhost:c2' ]
    [ "$(complete config device add c1 devname '')" = 'disk,gpu,infiniband,nic,pci,proxy,tpm,unix-block,unix-char,unix-hotplug,usb' ]
    [ "$(complete config device add c1 devname u)" = 'unix-block,unix-char,unix-hotplug,usb' ]
    [ "$(complete config device add c1 devname disk '')" = 'boot.,ceph.,initial.,io.,limits.,path=,pool=,propagation=,raw.,readonly=,recursive=,required=,shift=,size.,size=,source.,source=,user.' ]
    [ "$(complete config device add c1 devname gpu '')" = 'gputype=' ]
    [ "$(complete config device add c1 devname gpu gputype=)" = 'gputype=mdev,gputype=mig,gputype=physical,gputype=sriov' ]
    [ "$(complete config device add c1 devname gpu gputype=invalid '' || echo fail)" = '' ]
    [ "$(complete config device add c1 devname gpu gputype=mdev '')" = 'id=,mdev=,pci=,productid=,user.,vendorid=' ]
    [ "$(complete config device add c1 devname gpu gputype=mig '')" = 'id=,mig.,pci=,productid=,user.,vendorid=' ]
    [ "$(complete config device add c1 devname gpu gputype=physical '')" = 'gid=,id=,mode=,pci=,productid=,uid=,user.,vendorid=' ]
    [ "$(complete config device add c1 devname gpu gputype=sriov '')" = 'id=,pci=,productid=,user.,vendorid=' ]
    [ "$(complete config device add c1 devname infiniband '')" = 'hwaddr=,mtu=,name=,nictype=,parent=,user.' ]
    [ "$(complete config device add c1 devname pci '')" = 'address=,user.' ]
    [ "$(complete config device add c1 devname proxy '')" = 'bind=,connect=,gid=,listen=,mode=,nat=,proxy_protocol=,security.,uid=,user.' ]
    [ "$(complete config device add c1 devname tpm '')" = 'path=,pathrm=,user.' ]
    [ "$(complete config device add c1 devname unix-block '')" = 'gid=,major=,minor=,mode=,path=,required=,source=,uid=,user.' ]
    [ "$(complete config device add c1 devname unix-char '')" = 'gid=,major=,minor=,mode=,path=,required=,source=,uid=,user.' ]
    [ "$(complete config device add c1 devname unix-hotplug '')" = 'gid=,mode=,ownership.,productid=,required=,subsystem=,uid=,user.,vendorid=' ]
    [ "$(complete config device add c1 devname usb '')" = 'busnum=,devnum=,gid=,mode=,productid=,required=,serial=,uid=,user.,vendorid=' ]
    [ "$(complete config device add c1 devname nic '')" = 'network=,nictype=' ]
    [ "$(complete config device add c1 devname nic network=)" = "$(lxc query /1.0/networks?recursion=1 | jq --join-output --exit-status '[.[].name] | sort | "network=" + join(",network=")')" ]
    [ "$(complete config device add c1 devname nic network=lxdbr0 '' || echo fail)" = '' ]
    [ "$(complete config device add c1 devname nic nictype=)" = 'nictype=bridged,nictype=ipvlan,nictype=macvlan,nictype=ovn,nictype=p2p,nictype=physical,nictype=routed,nictype=sriov' ]
    [ "$(complete config device add c1 devname nic nictype=invalid '' || echo fail)" = '' ]
    [ "$(complete config device add c1 devname nic nictype=bridged '')" = 'boot.,host_name=,hwaddr=,ipv4.,ipv6.,limits.,mtu=,name=,network=,parent=,queue.,security.,user.,vlan.,vlan=' ]
    [ "$(complete config device add c1 devname nic nictype=ipvlan '')" = 'gvrp=,hwaddr=,ipv4.,ipv6.,mode=,mtu=,name=,parent=,user.,vlan=' ]
    [ "$(complete config device add c1 devname nic nictype=macvlan '')" = 'boot.,gvrp=,hwaddr=,mtu=,name=,network=,parent=,user.,vlan=' ]
    [ "$(complete config device add c1 devname nic nictype=ovn '')" = 'acceleration.,acceleration=,boot.,host_name=,hwaddr=,ipv4.,ipv6.,name=,nested=,network=,security.,user.,vlan=' ]
    [ "$(complete config device add c1 devname nic nictype=p2p '')" = 'boot.,host_name=,hwaddr=,ipv4.,ipv6.,limits.,mtu=,name=,nested=,peer=,queue.,user.' ]
    [ "$(complete config device add c1 devname nic nictype=physical '')" = 'boot.,gvrp=,hwaddr=,mtu=,name=,network=,parent=,user.,vlan=' ]
    [ "$(complete config device add c1 devname nic nictype=routed '')" = 'gvrp=,host_name=,hwaddr=,ipv4.,ipv6.,limits.,mtu=,name=,parent=,queue.,user.,vlan=' ]
    [ "$(complete config device add c1 devname nic nictype=sriov '')" = 'boot.,hwaddr=,mtu=,name=,network=,parent=,security.,user.,vlan=' ]
    [ "$(complete config device override '')" = 'c1,c2,localhost:' ]
    [ "$(complete config device override c)" = 'c1,c2' ]
    [ "$(complete config device override l)" = 'localhost:' ]
    [ "$(complete config device override localhost:)" = 'localhost:c1,localhost:c2' ]
    [ "$(complete config device override c1 devname '')" = 'disk,gpu,infiniband,nic,pci,proxy,tpm,unix-block,unix-char,unix-hotplug,usb' ]
    [ "$(complete config device override c1 devname u)" = 'unix-block,unix-char,unix-hotplug,usb' ]
    [ "$(complete config device override c1 devname disk '')" = 'boot.,ceph.,initial.,io.,limits.,path=,pool=,propagation=,raw.,readonly=,recursive=,required=,shift=,size.,size=,source.,source=,user.' ]
    [ "$(complete config device override c1 devname gpu '')" = 'gputype=' ]
    [ "$(complete config device override c1 devname gpu gputype=)" = 'gputype=mdev,gputype=mig,gputype=physical,gputype=sriov' ]
    [ "$(complete config device override c1 devname gpu gputype=invalid '' || echo fail)" = '' ]
    [ "$(complete config device override c1 devname gpu gputype=mdev '')" = 'id=,mdev=,pci=,productid=,user.,vendorid=' ]
    [ "$(complete config device override c1 devname gpu gputype=mig '')" = 'id=,mig.,pci=,productid=,user.,vendorid=' ]
    [ "$(complete config device override c1 devname gpu gputype=physical '')" = 'gid=,id=,mode=,pci=,productid=,uid=,user.,vendorid=' ]
    [ "$(complete config device override c1 devname gpu gputype=sriov '')" = 'id=,pci=,productid=,user.,vendorid=' ]
    [ "$(complete config device override c1 devname infiniband '')" = 'hwaddr=,mtu=,name=,nictype=,parent=,user.' ]
    [ "$(complete config device override c1 devname pci '')" = 'address=,user.' ]
    [ "$(complete config device override c1 devname proxy '')" = 'bind=,connect=,gid=,listen=,mode=,nat=,proxy_protocol=,security.,uid=,user.' ]
    [ "$(complete config device override c1 devname tpm '')" = 'path=,pathrm=,user.' ]
    [ "$(complete config device override c1 devname unix-block '')" = 'gid=,major=,minor=,mode=,path=,required=,source=,uid=,user.' ]
    [ "$(complete config device override c1 devname unix-char '')" = 'gid=,major=,minor=,mode=,path=,required=,source=,uid=,user.' ]
    [ "$(complete config device override c1 devname unix-hotplug '')" = 'gid=,mode=,ownership.,productid=,required=,subsystem=,uid=,user.,vendorid=' ]
    [ "$(complete config device override c1 devname usb '')" = 'busnum=,devnum=,gid=,mode=,productid=,required=,serial=,uid=,user.,vendorid=' ]
    [ "$(complete config device override c1 devname nic '')" = 'network=,nictype=' ]
    [ "$(complete config device override c1 devname nic network=)" = "$(lxc query /1.0/networks?recursion=1 | jq --join-output --exit-status '[.[].name] | sort | "network=" + join(",network=")')" ]
    [ "$(complete config device override c1 devname nic network=lxdbr0 '' || echo fail)" = '' ]
    [ "$(complete config device override c1 devname nic nictype=)" = 'nictype=bridged,nictype=ipvlan,nictype=macvlan,nictype=ovn,nictype=p2p,nictype=physical,nictype=routed,nictype=sriov' ]
    [ "$(complete config device override c1 devname nic nictype=invalid '' || echo fail)" = '' ]
    [ "$(complete config device override c1 devname nic nictype=bridged '')" = 'boot.,host_name=,hwaddr=,ipv4.,ipv6.,limits.,mtu=,name=,network=,parent=,queue.,security.,user.,vlan.,vlan=' ]
    [ "$(complete config device override c1 devname nic nictype=ipvlan '')" = 'gvrp=,hwaddr=,ipv4.,ipv6.,mode=,mtu=,name=,parent=,user.,vlan=' ]
    [ "$(complete config device override c1 devname nic nictype=macvlan '')" = 'boot.,gvrp=,hwaddr=,mtu=,name=,network=,parent=,user.,vlan=' ]
    [ "$(complete config device override c1 devname nic nictype=ovn '')" = 'acceleration.,acceleration=,boot.,host_name=,hwaddr=,ipv4.,ipv6.,name=,nested=,network=,security.,user.,vlan=' ]
    [ "$(complete config device override c1 devname nic nictype=p2p '')" = 'boot.,host_name=,hwaddr=,ipv4.,ipv6.,limits.,mtu=,name=,nested=,peer=,queue.,user.' ]
    [ "$(complete config device override c1 devname nic nictype=physical '')" = 'boot.,gvrp=,hwaddr=,mtu=,name=,network=,parent=,user.,vlan=' ]
    [ "$(complete config device override c1 devname nic nictype=routed '')" = 'gvrp=,host_name=,hwaddr=,ipv4.,ipv6.,limits.,mtu=,name=,parent=,queue.,user.,vlan=' ]
    [ "$(complete config device override c1 devname nic nictype=sriov '')" = 'boot.,hwaddr=,mtu=,name=,network=,parent=,security.,user.,vlan=' ]
    [ "$(complete profile device get '')" = 'default,localhost:' ]
    [ "$(complete profile device get d)" = 'default' ]
    [ "$(complete profile device get l)" = 'localhost:' ]
    [ "$(complete profile device get localhost:)" = 'localhost:default' ]
    [ "$(complete profile device get default '')" = 'eth0,root' ]
    [ "$(complete profile device remove '')" = 'default,localhost:' ]
    [ "$(complete profile device remove d)" = 'default' ]
    [ "$(complete profile device remove l)" = 'localhost:' ]
    [ "$(complete profile device remove localhost:)" = 'localhost:default' ]
    [ "$(complete profile device remove default '')" = 'eth0,root' ]
    [ "$(complete profile device show '')" = 'default,localhost:' ]
    [ "$(complete profile device show d)" = 'default' ]
    [ "$(complete profile device show l)" = 'localhost:' ]
    [ "$(complete profile device show localhost:)" = 'localhost:default' ]
    [ "$(complete profile device show default '')" = 'eth0,root' ]
    [ "$(complete profile device unset '')" = 'default,localhost:' ]
    [ "$(complete profile device unset d)" = 'default' ]
    [ "$(complete profile device unset l)" = 'localhost:' ]
    [ "$(complete profile device unset localhost:)" = 'localhost:default' ]
    [ "$(complete profile device unset default '')" = 'eth0,root' ]

    echo '  image'
    [ "$(complete image copy '')" = "images:,localhost:,testimage,ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:" ]
    [ "$(complete image copy l)" = 'localhost:' ]
    [ "$(complete image copy u)" = 'ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:' ]
    [ "$(complete image copy localhost:)" = "localhost:testimage,localhost:ubuntu-vm" ]
    [ "$(complete image copy localhost:testimage '')" = 'localhost:' ]
    [ "$(complete image delete '')" = "localhost:,testimage,ubuntu-vm" ]
    [ "$(complete image delete l)" = 'localhost:' ]
    [ "$(complete image delete u || echo fail)" = 'ubuntu-vm' ]
    [ "$(complete image delete localhost:)" = "localhost:testimage,localhost:ubuntu-vm" ]
    [ "$(complete image edit '')" = "localhost:,testimage,ubuntu-vm" ]
    [ "$(complete image edit l)" = 'localhost:' ]
    [ "$(complete image edit u || echo fail)" = 'ubuntu-vm' ]
    [ "$(complete image edit localhost:)" = "localhost:testimage,localhost:ubuntu-vm" ]
    [ "$(complete image export '')" = "images:,localhost:,testimage,ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:" ]
    [ "$(complete image export l)" = 'localhost:' ]
    [ "$(complete image export u)" = 'ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:' ]
    [ "$(complete image export localhost:)" = "localhost:testimage,localhost:ubuntu-vm" ]
    [ "$(complete image get-property '')" = "images:,localhost:,testimage,ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:" ]
    [ "$(complete image get-property l)" = 'localhost:' ]
    [ "$(complete image get-property u)" = 'ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:' ]
    [ "$(complete image get-property localhost:)" = "localhost:testimage,localhost:ubuntu-vm" ]
    [ "$(complete image set-property '')" = "localhost:,testimage,ubuntu-vm" ]
    [ "$(complete image set-property l)" = 'localhost:' ]
    [ "$(complete image set-property u || echo fail)" = 'ubuntu-vm' ]
    [ "$(complete image set-property localhost:)" = "localhost:testimage,localhost:ubuntu-vm" ]
    [ "$(completion_directive image import '')" = ':0' ]
    [ "$(complete image info '')" = "images:,localhost:,testimage,ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:" ]
    [ "$(complete image info l)" = 'localhost:' ]
    [ "$(complete image info u)" = 'ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:' ]
    [ "$(complete image info localhost:)" = "localhost:testimage,localhost:ubuntu-vm" ]
    [ "$(complete image show '')" = "images:,localhost:,testimage,ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:" ]
    [ "$(complete image show l)" = 'localhost:' ]
    [ "$(complete image show u)" = 'ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:' ]
    [ "$(complete image show localhost:)" = "localhost:testimage,localhost:ubuntu-vm" ]
    [ "$(complete image refresh '')" = "images:,localhost:,testimage,ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:" ]
    [ "$(complete image refresh l)" = 'localhost:' ]
    [ "$(complete image refresh u)" = 'ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:' ]
    [ "$(complete image refresh localhost:)" = "localhost:testimage,localhost:ubuntu-vm" ]
    [ "$(complete image refresh localhost:testimage '')" = "localhost:,testimage,ubuntu-vm" ]

    # Test completions where no aliases are available.
    testimage_fingerprint="$(lxc image list -f csv -c F testimage)"
    testimage_fingerprint_prefix="$(echo "${testimage_fingerprint}" | cut -c1-12)"
    lxc image alias delete testimage
    [ "$(complete image copy '')" = "${testimage_fingerprint_prefix},images:,localhost:,ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:" ]
    [ "$(complete image copy l)" = 'localhost:' ]
    [ "$(complete image copy u)" = 'ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:' ]
    [ "$(complete image copy localhost:)" = "localhost:${testimage_fingerprint_prefix},localhost:ubuntu-vm" ]
    [ "$(complete image copy localhost:testimage '')" = 'localhost:' ]
    [ "$(complete image delete '')" = "${testimage_fingerprint_prefix},localhost:,ubuntu-vm" ]
    [ "$(complete image delete l)" = 'localhost:' ]
    [ "$(complete image delete u || echo fail)" = 'ubuntu-vm' ]
    [ "$(complete image delete localhost:)" = "localhost:${testimage_fingerprint_prefix},localhost:ubuntu-vm" ]
    [ "$(complete image edit '')" = "${testimage_fingerprint_prefix},localhost:,ubuntu-vm" ]
    [ "$(complete image edit l)" = 'localhost:' ]
    [ "$(complete image edit u || echo fail)" = 'ubuntu-vm' ]
    [ "$(complete image edit localhost:)" = "localhost:${testimage_fingerprint_prefix},localhost:ubuntu-vm" ]
    [ "$(complete image export '')" = "${testimage_fingerprint_prefix},images:,localhost:,ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:" ]
    [ "$(complete image export l)" = 'localhost:' ]
    [ "$(complete image export u)" = 'ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:' ]
    [ "$(complete image export localhost:)" = "localhost:${testimage_fingerprint_prefix},localhost:ubuntu-vm" ]
    [ "$(complete image get-property '')" = "${testimage_fingerprint_prefix},images:,localhost:,ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:" ]
    [ "$(complete image get-property l)" = 'localhost:' ]
    [ "$(complete image get-property u)" = 'ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:' ]
    [ "$(complete image get-property localhost:)" = "localhost:${testimage_fingerprint_prefix},localhost:ubuntu-vm" ]
    [ "$(complete image set-property '')" = "${testimage_fingerprint_prefix},localhost:,ubuntu-vm" ]
    [ "$(complete image set-property l)" = 'localhost:' ]
    [ "$(complete image set-property u || echo fail)" = 'ubuntu-vm' ]
    [ "$(complete image set-property localhost:)" = "localhost:${testimage_fingerprint_prefix},localhost:ubuntu-vm" ]
    [ "$(completion_directive image import '')" = ':0' ]
    [ "$(complete image info '')" = "${testimage_fingerprint_prefix},images:,localhost:,ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:" ]
    [ "$(complete image info l)" = 'localhost:' ]
    [ "$(complete image info u)" = 'ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:' ]
    [ "$(complete image info localhost:)" = "localhost:${testimage_fingerprint_prefix},localhost:ubuntu-vm" ]
    [ "$(complete image show '')" = "${testimage_fingerprint_prefix},images:,localhost:,ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:" ]
    [ "$(complete image show l)" = 'localhost:' ]
    [ "$(complete image show u)" = 'ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:' ]
    [ "$(complete image show localhost:)" = "localhost:${testimage_fingerprint_prefix},localhost:ubuntu-vm" ]
    [ "$(complete image refresh '')" = "${testimage_fingerprint_prefix},images:,localhost:,ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:" ]
    [ "$(complete image refresh l)" = 'localhost:' ]
    [ "$(complete image refresh u)" = 'ubuntu-daily:,ubuntu-minimal-daily:,ubuntu-minimal:,ubuntu-vm,ubuntu:' ]
    [ "$(complete image refresh localhost:)" = "localhost:${testimage_fingerprint_prefix},localhost:ubuntu-vm" ]
    [ "$(complete image refresh localhost:testimage '')" = "${testimage_fingerprint_prefix},localhost:,ubuntu-vm" ]

    echo '  image alias'
    lxc image alias create testimage "${testimage_fingerprint}"
    [ "$(complete image alias create '')" = 'localhost:' ]
    ubuntu_vm_fingerprint="$(lxc image list -f csv -c F ubuntu-vm)"
    [ "$(complete image alias create foo '')" = "$(printf '%s\n' "${testimage_fingerprint}" "${ubuntu_vm_fingerprint}" | sort | paste -sd,)" ]
    [ "$(complete image alias delete '')" = 'localhost:,testimage,ubuntu-vm' ]
    [ "$(complete image alias rename '')" = 'localhost:,testimage,ubuntu-vm' ]
    [ "$(complete image alias delete '')" = 'localhost:,testimage,ubuntu-vm' ]
    [ "$(complete image alias rename '')" = 'localhost:,testimage,ubuntu-vm' ]

    echo '  unsafe completions'
    # Image alias names are not validated, so they can be used to check that completions containing unsafe characters are omitted.
    # shellcheck disable=SC2016 # Expansion characters are intentionally literal.
    unsafe_aliases=('unsafe alias' $'unsafe\talias' $'unsafe\nalias' $'unsafe\x01alias' "unsafe'alias" 'unsafe"alias' 'unsafe$alias' 'unsafe$(id)' 'unsafe`id`' 'unsafe&alias' 'unsafe;alias' 'unsafe|alias' 'unsafe<alias>' 'unsafe?alias' 'unsafe*alias' 'unsafe[alias]' 'unsafe{alias}' 'unsafe#alias' 'unsafe\alias' 'unsafe~alias' 'unsafe@alias' 'unsafe,alias' 'unsafe!alias')
    for alias in "${unsafe_aliases[@]}"; do
      lxc image alias create "${alias}" "${testimage_fingerprint}"
    done

    lxc image alias create unsafe-but-not-really "${testimage_fingerprint}"
    [ "$(complete image alias delete unsafe)" = 'unsafe-but-not-really' ]
    [ "$(complete image alias rename unsafe)" = 'unsafe-but-not-really' ]
    [ "$(complete image delete unsafe)" = 'unsafe-but-not-really' ]
    [ "$(complete image show unsafe)" = 'unsafe-but-not-really' ]
    [ "$(complete image show localhost:unsafe)" = 'localhost:unsafe-but-not-really' ]
    [ "$(complete launch unsafe)" = 'unsafe-but-not-really' ]
    [ "$(complete image alias delete '')" = 'localhost:,testimage,ubuntu-vm,unsafe-but-not-really' ]
    lxc image alias delete unsafe-but-not-really

    for alias in "${unsafe_aliases[@]}"; do
      lxc image alias delete "${alias}"
    done

    lxc delete c1 c2 -f
}
