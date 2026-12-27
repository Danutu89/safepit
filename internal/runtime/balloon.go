package runtime

// Memory that the guest has freed.
//
// What a guest touched once stayed with its VMM until the VM ended, also when
// nothing in the guest used it any more. Firecracker's balloon device takes
// reports of free memory: a couple of seconds after memory becomes free, the
// guest's kernel lists the free stretches of 2 MiB and more, and Firecracker
// gives them back to the host. The guest waits with their reuse until that is
// done, and then finds zeros. The balloon itself stays empty, so it takes
// nothing from the guest.
//
// After a restore there is no userfaultfd in the way. The node fills the memory
// and unregisters it before the guest runs (loadMemory), so a page that was given
// back is an ordinary fault, which the host's kernel answers. A memory file that
// the VMM maps itself is replaced there with empty memory, by Firecracker.
//
// Not used: free page hinting, which can free memory that the guest has taken
// again.

type fcBalloon struct {
	AmountMiB         int  `json:"amount_mib"`
	DeflateOnOOM      bool `json:"deflate_on_oom"`
	FreePageReporting bool `json:"free_page_reporting"`
}

// balloon is the body of PUT /balloon, or nil for a VM without one. Before 1.17
// the VMM maps the memory file at every restore, and each stretch that is given
// back splits that mapping. A snapshot keeps the balloon that it was made with,
// so this is part of warmKey.
func (f *Firecracker) balloon() any {
	if f.NoFreePageReporting || !f.versionAtLeast(1, 17) {
		return nil
	}
	return fcBalloon{DeflateOnOOM: true, FreePageReporting: true}
}
