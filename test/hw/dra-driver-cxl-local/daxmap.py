"""Map a devdax device and flush CPU cache lines of the mapping.

A store to mapped memory can stay in a CPU cache, and a load can come from
the cache. Two addresses that reach the same memory (aliasing) then hold
different data until the cache writes the lines back, so a pattern check
misses the aliasing. DaxMap.flush writes back and invalidates cache lines
(CLFLUSH) and then orders the loads and stores (MFENCE), as the address
line probe of the driver does. It needs x86-64.
"""
import ctypes
import mmap
import os
import platform

# The machine code of flush(addr, count, stride) in the System V AMD64
# calling convention. It flushes count cache lines, stride bytes apart,
# from addr on, and then runs MFENCE.
#    0: test rsi, rsi      48 85 f6
#    3: je 0x10            74 0b
#    5: clflush [rdi]      0f ae 3f
#    8: add rdi, rdx       48 01 d7
#    b: dec rsi            48 ff ce
#    e: jne 0x5            75 f5
#   10: mfence             0f ae f0
#   13: ret                c3
FLUSH_CODE = bytes.fromhex("4885f6740b0fae3f4801d748ffce75f50faef0c3")


class DaxMap:
    """A shared mapping of the first size bytes of the device dev, read-only
    unless writable. mem is a ctypes char array over the mapping."""

    def __init__(self, dev, size, writable):
        if platform.machine() != "x86_64":
            raise OSError("flushing CPU cache lines needs x86-64, not %s" % platform.machine())
        libc = ctypes.CDLL(None, use_errno=True)
        libc.mmap.restype = ctypes.c_void_p
        libc.mmap.argtypes = (ctypes.c_void_p, ctypes.c_size_t, ctypes.c_int,
                              ctypes.c_int, ctypes.c_int, ctypes.c_long)
        # Python's mmap gives no address of a read-only mapping, so the
        # device is mapped with libc.
        fd = os.open(dev, os.O_RDWR if writable else os.O_RDONLY)
        prot = mmap.PROT_READ | (mmap.PROT_WRITE if writable else 0)
        addr = libc.mmap(None, size, prot, mmap.MAP_SHARED, fd, 0)
        err = ctypes.get_errno()
        os.close(fd)
        if addr is None or addr == ctypes.c_void_p(-1).value:
            raise OSError(err, "mmap %s: %s" % (dev, os.strerror(err)))
        self.addr = addr
        self.mem = (ctypes.c_char * size).from_address(addr)
        self.code = mmap.mmap(-1, len(FLUSH_CODE), prot=mmap.PROT_READ | mmap.PROT_WRITE | mmap.PROT_EXEC)
        self.code.write(FLUSH_CODE)
        proto = ctypes.CFUNCTYPE(None, ctypes.c_void_p, ctypes.c_size_t, ctypes.c_size_t)
        self.flush_code = proto(ctypes.addressof(ctypes.c_char.from_buffer(self.code)))

    def flush(self, off, count=1, stride=0):
        """Write back and invalidate count cache lines, stride bytes apart,
        from offset off on, and order the loads and stores after them."""
        self.flush_code(self.addr + off, count, stride)
