"""Tests for the HIXL runtime seam: runtime loading, addressing, mapping."""

import unittest


class TestRuntimeAvailability(unittest.TestCase):
    def test_source_review_pin_is_provenance_only(self):
        from gpustack_model_transfer.backends.hixl import PINNED_COMMIT, PINNED_VERSION

        self.assertTrue(PINNED_VERSION)
        self.assertEqual(len(PINNED_COMMIT), 40)
        self.assertEqual(PINNED_COMMIT, "cf8617188bbcc48e5eeca27572ea27bb80622da4")

    def test_injected_versions_do_not_control_admission(self):
        from gpustack_model_transfer.backends.hixl import load_runtime
        from gpustack_model_transfer.backends.hixl.testing import FakeHixlAPI

        for version in ("", "0.0.0", "9.9.9", "development"):
            with self.subTest(version=version):
                api = FakeHixlAPI(version=version)
                self.assertIs(load_runtime(api=api), api)

    def test_installed_runtime_does_not_read_version_for_admission(self):
        from unittest.mock import patch

        from gpustack_model_transfer.backends.hixl import runtime

        with (
            patch.object(runtime, "_importable", return_value=True),
            patch.object(
                runtime, "_hixl_version", side_effect=AssertionError("version gate")
            ),
        ):
            self.assertIsInstance(runtime.load_runtime(), runtime.RealHixlAPI)

    def test_missing_version_metadata_is_unknown(self):
        from importlib import metadata
        from unittest.mock import patch

        from gpustack_model_transfer.backends.hixl import runtime

        with patch.object(
            metadata, "version", side_effect=metadata.PackageNotFoundError
        ):
            self.assertEqual(runtime._hixl_version(), "")

    def test_missing_runtime_is_a_typed_refusal(self):
        from unittest.mock import patch

        from gpustack_model_transfer.backends.hixl import runtime

        with patch.object(runtime, "_importable", return_value=False):
            with self.assertRaises(runtime.RuntimeUnavailableError):
                runtime.load_runtime()


class TestAddressOf(unittest.TestCase):
    """The address a registration pins is the data address, never a
    temporary copy's."""

    def test_a_writable_host_buffer_answers_without_raising(self):
        from gpustack_model_transfer.backends.hixl.runtime import _address_of

        buffer = bytearray(64)
        buffer[0] = 0x5A
        address = _address_of(buffer)
        self.assertIsInstance(address, int)
        self.assertGreater(address, 0)

    def test_a_writable_memoryview_answers_the_same_address(self):
        from ctypes import addressof, c_char

        from gpustack_model_transfer.backends.hixl.runtime import _address_of

        buffer = bytearray(32)
        self.assertEqual(
            _address_of(memoryview(buffer)), addressof(c_char.from_buffer(buffer))
        )

    def test_an_npu_tensor_answers_through_data_ptr(self):
        from gpustack_model_transfer.backends.hixl.runtime import _address_of

        class FakeNpuTensor:
            def data_ptr(self) -> int:
                return 0xCAFEBABE

        self.assertEqual(_address_of(FakeNpuTensor()), 0xCAFEBABE)

    def test_a_readonly_view_is_refused(self):
        from gpustack_model_transfer.backends.hixl.runtime import _address_of

        with self.assertRaises(TypeError):
            _address_of(memoryview(b"readonly"))

    def test_bytes_are_refused_like_any_readonly_source(self):
        from gpustack_model_transfer.backends.hixl.runtime import _address_of

        # A read-only snapshot has no writable storage to register, and a
        # temporary copy's address is freed on return: a dangling pointer
        # is not a stable copied address, so bytes are refused outright.
        with self.assertRaises(TypeError):
            _address_of(b"0123456789abcdef")


class StubHixlModule:
    """The pinned binding's shape (hixl 0.0.1, commit cd4c5e86) for
    mapping tests: Hixl() plus initialize, one register_mem call per
    buffer returning (status, handle), status-returning
    connect/disconnect/deregister_mem, transfer_async/
    get_transfer_status, and the name set the surface check requires."""

    SUCCESS = 0

    class MemDesc:
        def __init__(self, addr, length):
            self.addr = addr
            self.len = length
            self.local_only = False

    class MemType:
        MEM_HOST = "MEM_HOST"
        MEM_DEVICE = "MEM_DEVICE"

    class TransferOp:
        READ = "READ"
        WRITE = "WRITE"

    class TransferStatus:
        WAITING = "WAITING"
        COMPLETED = "COMPLETED"
        TIMEOUT = "TIMEOUT"
        FAILED = "FAILED"

    class TransferOpDesc:
        def __init__(self, local_addr, remote_addr, length):
            self.local_addr = local_addr
            self.remote_addr = remote_addr
            self.len = length

    class Hixl:
        def __init__(self):
            self.calls = []
            self.next_handle = 1000

        def initialize(self, local_engine, options):
            self.calls.append(("initialize", local_engine, dict(options)))
            return StubHixlModule.SUCCESS

        def finalize(self):
            self.calls.append(("finalize",))
            return StubHixlModule.SUCCESS

        def register_mem(self, desc, mem_type):
            self.calls.append(("register_mem", desc, mem_type))
            self.next_handle += 1
            return (StubHixlModule.SUCCESS, self.next_handle)

        def deregister_mem(self, handle):
            self.calls.append(("deregister_mem", handle))
            return StubHixlModule.SUCCESS

        def connect(self, remote_engine, timeout_in_millis=1000):
            self.calls.append(("connect", remote_engine))
            return StubHixlModule.SUCCESS

        def disconnect(self, remote_engine, timeout_in_millis=1000):
            self.calls.append(("disconnect", remote_engine))
            return StubHixlModule.SUCCESS

        def transfer_async(self, remote_engine, op, op_descs):
            self.calls.append(("transfer_async", remote_engine, op, list(op_descs)))
            return (StubHixlModule.SUCCESS, len(self.calls))

        def get_transfer_status(self, request):
            self.calls.append(("get_transfer_status", request))
            return (StubHixlModule.SUCCESS, StubHixlModule.TransferStatus.COMPLETED)


def real_hixl_api_on(module):
    """A RealHixlAPI bound to a stub module, for refusal-shape tests."""
    from gpustack_model_transfer.backends.hixl.runtime import RealHixlAPI

    api = RealHixlAPI()
    api._hixl = module()
    return api


class TestRealApiSurface(unittest.TestCase):
    """The real wrapper maps onto the pinned binding, or refuses named."""

    def api(self, module=None):
        from gpustack_model_transfer.backends.hixl.runtime import RealHixlAPI

        api = RealHixlAPI()
        api._hixl = module if module is not None else StubHixlModule()
        return api

    def test_a_binding_missing_the_pinned_surface_is_a_typed_refusal(self):
        from gpustack_model_transfer.backends.hixl.runtime import (
            PINNED_COMMIT,
            RealHixlAPI,
            VersionMismatchError,
        )

        class Missing:
            pass

        api = RealHixlAPI()
        with self.assertRaises(VersionMismatchError) as caught:
            api._check_surface(Missing)
        self.assertIn("Hixl", str(caught.exception))
        self.assertIn(PINNED_COMMIT[:12], str(caught.exception))

        class Partial:
            class Hixl:
                def connect(self, remote_engine, timeout_in_millis=1000):
                    return None

        with self.assertRaises(VersionMismatchError) as caught:
            api._check_surface(Partial())
        self.assertIn("register_mem", str(caught.exception))

    def test_surface_check_accepts_valid_memdesc_local_only_plain_fakes(self):
        from gpustack_model_transfer.backends.hixl.runtime import RealHixlAPI

        api = RealHixlAPI()
        api._check_surface(StubHixlModule())

        class ClassAttrMemDesc:
            local_only = False

            def __init__(self, addr, length):
                self.addr = addr
                self.len = length

        class ClassAttrModule(StubHixlModule):
            MemDesc = ClassAttrMemDesc

        api._check_surface(ClassAttrModule())

    def test_surface_check_rejects_missing_or_invalid_memdesc_local_only(self):
        from gpustack_model_transfer.backends.hixl.runtime import (
            PINNED_COMMIT,
            RealHixlAPI,
            VersionMismatchError,
        )

        class SlottedNoLocalOnly:
            __slots__ = ("addr", "len")

            def __init__(self, addr, length):
                self.addr = addr
                self.len = length

        class PlainNoLocalOnly:
            def __init__(self, addr, length):
                self.addr = addr
                self.len = length

        class NonBoolInitial:
            def __init__(self, addr, length):
                self.addr = addr
                self.len = length
                self.local_only = 0

        class CoercingToInt:
            def __init__(self, addr, length):
                self.addr = addr
                self.len = length
                self._local_only = False

            @property
            def local_only(self):
                return self._local_only

            @local_only.setter
            def local_only(self, value):
                self._local_only = int(value)

        class ReadOnlyLocalOnly:
            def __init__(self, addr, length):
                self.addr = addr
                self.len = length

            @property
            def local_only(self):
                return False

        class DroppedWriteLocalOnly:
            def __init__(self, addr, length):
                self.addr = addr
                self.len = length

            @property
            def local_only(self):
                return False

            @local_only.setter
            def local_only(self, value):
                return None

        class BrokenCtor:
            def __init__(self, addr, length):
                raise TypeError("bad ctor")

        api = RealHixlAPI()
        for label, bad_mem_desc in (
            ("slotted_missing", SlottedNoLocalOnly),
            ("plain_missing", PlainNoLocalOnly),
            ("non_bool_initial", NonBoolInitial),
            ("coercing_int", CoercingToInt),
            ("read_only", ReadOnlyLocalOnly),
            ("dropped_write", DroppedWriteLocalOnly),
            ("broken_ctor", BrokenCtor),
        ):
            with self.subTest(case=label):

                class BadModule(StubHixlModule):
                    MemDesc = bad_mem_desc

                with self.assertRaises(VersionMismatchError) as caught:
                    api._check_surface(BadModule())
                self.assertIn("local_only", str(caught.exception))
                self.assertIn(PINNED_COMMIT[:12], str(caught.exception))

    def test_create_agent_requires_a_local_engine_identity(self):
        api = self.api()
        with self.assertRaises(ValueError):
            api.create_agent("reader", {})

    def test_create_agent_initializes_with_the_local_engine(self):
        api = self.api()
        agent = api.create_agent("reader", {"local_engine": "reader@node-a"})
        self.assertEqual(agent.client.calls[0], ("initialize", "reader@node-a", {}))
        self.assertEqual(agent.name, "reader")

    def test_create_agent_refuses_a_failed_initialize(self):
        class Refusing(StubHixlModule):
            class Hixl(StubHixlModule.Hixl):
                def initialize(self, local_engine, options):
                    return 3

        with self.assertRaises(RuntimeError):
            real_hixl_api_on(Refusing).create_agent(
                "reader", {"local_engine": "reader@node-a"}
            )

    def test_initialize_options_must_be_a_str_map(self):
        api = self.api()
        with self.assertRaises(ValueError):
            api.create_agent(
                "reader", {"local_engine": "e", "initialize_options": {"k": 1}}
            )

    def test_registration_registers_each_window_with_its_own_handle(self):
        api = self.api()
        agent = api.create_agent("reader", {"local_engine": "reader@node-a"})
        registration = api.register_memory(
            agent, {"window-0": bytearray(64), "window-1": bytearray(32)}
        )
        register_calls = [
            call for call in agent.client.calls if call[0] == "register_mem"
        ]
        self.assertEqual(len(register_calls), 2)
        first_desc, first_type = register_calls[0][1], register_calls[0][2]
        self.assertIsInstance(first_desc, StubHixlModule.MemDesc)
        self.assertEqual(first_desc.len, 64)
        self.assertEqual(first_type, StubHixlModule.MemType.MEM_HOST)
        self.assertEqual(sorted(registration.handles.values()), [1001, 1002])
        self.assertEqual(registration.windows["window-0"]["len"], 64)
        self.assertEqual(registration.windows["window-0"]["type"], "HOST")

    def test_a_cpu_tensor_registers_as_host_memory_with_true_extent(self):
        # A CPU tensor also answers data_ptr(); the device contract, not
        # the pointer's existence, decides the memory class, and the
        # extent is numel*element_size, never len().
        api = self.api()

        class FakeCpuTensor:
            device = type("Device", (), {"type": "cpu"})()

            def data_ptr(self):
                return 0x1111

            def numel(self):
                return 10

            def element_size(self):
                return 4

            def is_contiguous(self):
                return True

        agent = api.create_agent("reader", {"local_engine": "reader@node-a"})
        registration = api.register_memory(agent, {"w": FakeCpuTensor()})
        kind, desc, mem_type = agent.client.calls[1]
        self.assertEqual(kind, "register_mem")
        self.assertEqual(desc.len, 40)
        self.assertEqual(mem_type, StubHixlModule.MemType.MEM_HOST)
        self.assertEqual(
            registration.windows["w"], {"addr": 0x1111, "len": 40, "type": "HOST"}
        )

    def test_register_memory_ignores_stray_registration_bytes_and_verifies_acl_block(
        self,
    ):
        from gpustack_model_transfer.source.memory import (
            AclBlock,
            allocate_roce_host_mmap_block,
            release_roce_host_mmap_block,
        )

        class StrayCpuTensor:
            device = type("Device", (), {"type": "cpu"})()
            registration_bytes = 64 << 20

            def data_ptr(self):
                return 0x4444

            def numel(self):
                return 16

            def element_size(self):
                return 4

            def is_contiguous(self):
                return True

        api = self.api()
        agent = api.create_agent("reader", {"local_engine": "reader@node-a"})
        owned_block = allocate_roce_host_mmap_block("weights", 128, None)
        try:
            registration = api.register_memory(
                agent, {"generic": StrayCpuTensor(), "owned": owned_block}
            )
            register_calls = [
                call for call in agent.client.calls if call[0] == "register_mem"
            ]
            self.assertEqual(register_calls[0][1].len, 64)
            self.assertEqual(registration.windows["generic"]["len"], 64)
            self.assertEqual(register_calls[1][1].len, 2 << 20)
            self.assertEqual(registration.windows["owned"]["len"], 128)
        finally:
            release_roce_host_mmap_block(owned_block)

        for aligned_offset, reg_bytes, alloc_bytes in (
            (-1, 64, 128),
            (0, 32, 128),
            (64, 128, 128),
        ):
            with self.subTest(
                aligned_offset=aligned_offset,
                reg_bytes=reg_bytes,
                alloc_bytes=alloc_bytes,
            ):
                bad_block = AclBlock(
                    "bad", 64, None, 2 << 20, aligned_offset=aligned_offset
                )
                bad_block.registration_bytes = reg_bytes
                bad_block.allocation_bytes = alloc_bytes
                with self.assertRaises(ValueError):
                    api.register_memory(agent, {"bad": bad_block})

        # Mismatched aligned_offset (e.g. default 0 when address > allocation_address),
        # invalid allocation_address, or truncated mmap must fail before register_mem.
        import mmap

        before_calls = len(agent.client.calls)
        mismatched_offset = AclBlock("sub", 64, None, 4 << 20)
        mismatched_offset.allocation_address = 2 << 20
        mismatched_offset.allocation_bytes = 4 << 20
        mismatched_offset.registration_bytes = 4 << 20
        with self.assertRaises(ValueError):
            api.register_memory(agent, {"sub": mismatched_offset})

        below_base = AclBlock("below", 64, None, 2 << 20, aligned_offset=0)
        below_base.allocation_address = 4 << 20
        below_base.allocation_bytes = 4 << 20
        below_base.registration_bytes = 2 << 20
        with self.assertRaises(ValueError):
            api.register_memory(agent, {"below": below_base})

        nonpositive_base = AclBlock("zero-base", 64, None, 2 << 20, aligned_offset=0)
        nonpositive_base.allocation_address = 0
        nonpositive_base.allocation_bytes = 4 << 20
        nonpositive_base.registration_bytes = 2 << 20
        with self.assertRaises(ValueError):
            api.register_memory(agent, {"zero-base": nonpositive_base})

        short_map = mmap.mmap(-1, 4096)
        try:
            truncated_map = AclBlock(
                "trunc",
                64,
                None,
                2 << 20,
                allocator_kind="mmap",
                mapping=short_map,
                aligned_offset=0,
            )
            truncated_map.allocation_address = 2 << 20
            truncated_map.allocation_bytes = 4 << 20
            truncated_map.registration_bytes = 2 << 20
            with self.assertRaises(ValueError):
                api.register_memory(agent, {"trunc": truncated_map})
        finally:
            short_map.close()

        self.assertEqual(len(agent.client.calls), before_calls)

    def test_a_device_tensor_registers_as_device_memory(self):
        api = self.api()

        class FakeNpuTensor:
            device = type("Device", (), {"type": "npu"})()

            def data_ptr(self):
                return 0x2222

            def numel(self):
                return 3

            def element_size(self):
                return 2

            def is_contiguous(self):
                return True

        agent = api.create_agent("reader", {"local_engine": "reader@node-a"})
        registration = api.register_memory(agent, {"w": FakeNpuTensor()})
        _kind, _desc, mem_type = agent.client.calls[1]
        self.assertEqual(mem_type, StubHixlModule.MemType.MEM_DEVICE)
        self.assertEqual(registration.windows["w"]["type"], "DEVICE")

    def test_a_noncontiguous_tensor_is_refused(self):
        class Strided:
            device = type("Device", (), {"type": "cpu"})()

            def data_ptr(self):
                return 0x3333

            def numel(self):
                return 4

            def element_size(self):
                return 2

            def is_contiguous(self):
                return False

        with self.assertRaises(TypeError):
            self.api().register_memory(None, {"w": Strided()})

    def test_registration_rolls_back_earlier_handles_on_a_later_refusal(self):
        api = self.api()

        class HalfRefusing(StubHixlModule):
            class Hixl(StubHixlModule.Hixl):
                def register_mem(self, desc, mem_type):
                    if len([c for c in self.calls if c[0] == "register_mem"]) >= 1:
                        return (2, 0)
                    self.calls.append(("register_mem", desc, mem_type))
                    return (StubHixlModule.SUCCESS, 7001)

        api = real_hixl_api_on(HalfRefusing)
        agent = api.create_agent("reader", {"local_engine": "reader@node-a"})
        with self.assertRaises(RuntimeError):
            api.register_memory(agent, {"w0": bytearray(16), "w1": bytearray(16)})
        rollbacks = [call for call in agent.client.calls if call[0] == "deregister_mem"]
        self.assertEqual(rollbacks, [("deregister_mem", 7001)])

    def test_registration_rollback_refusal_retains_handles_and_buffers(self):
        from gpustack_model_transfer.backends.hixl.runtime import (
            RegistrationRetainedError,
            release_retained,
            retained_registrations,
        )

        api = self.api()

        class Stuck(StubHixlModule):
            class Hixl(StubHixlModule.Hixl):
                def register_mem(self, desc, mem_type):
                    if len([c for c in self.calls if c[0] == "register_mem"]) >= 1:
                        return (2, 0)
                    self.calls.append(("register_mem", desc, mem_type))
                    return (StubHixlModule.SUCCESS, 7001)

                def deregister_mem(self, handle):
                    return 9

        api = real_hixl_api_on(Stuck)
        agent = api.create_agent("reader", {"local_engine": "reader@node-a"})
        window = bytearray(16)
        before = len(retained_registrations())
        with self.assertRaises(RegistrationRetainedError) as caught:
            api.register_memory(agent, {"w0": window, "w1": bytearray(16)})
        retainment = caught.exception.retainment
        # The exact native handle and a strong buffer reference are held
        # by a live quarantine owner: naming the leak would retain nothing.
        self.assertEqual(retainment.handles, {"w0": 7001})
        self.assertIs(retainment.buffers["w0"], window)
        self.assertEqual(len(retained_registrations()), before + 1)
        self.assertTrue(release_retained(retainment))

    def test_deregister_refusal_retains_the_handle_for_a_retry(self):
        from gpustack_model_transfer.backends.hixl.runtime import (
            RegistrationRetainedError,
        )

        api = self.api()

        class Refusing(StubHixlModule):
            class Hixl(StubHixlModule.Hixl):
                deregister_calls = 0

                def deregister_mem(self, handle):
                    type(self).deregister_calls += 1
                    if type(self).deregister_calls == 1:
                        return 8
                    return StubHixlModule.SUCCESS

        api = real_hixl_api_on(Refusing)
        agent = api.create_agent("reader", {"local_engine": "reader@node-a"})
        registration = api.register_memory(agent, {"w0": bytearray(16)})
        with self.assertRaises(RegistrationRetainedError) as caught:
            api.deregister(agent, registration)
        # The refused handle stays on the registration: a retry cannot
        # double-free, and the refusal cannot silently drop it.
        self.assertEqual(registration.handles, {"w0": 1001})
        self.assertIn("w0", caught.exception.retainment.handles)
        api.deregister(agent, registration)
        self.assertEqual(registration.handles, {})

    def test_a_register_refusal_is_a_loud_error(self):
        class Refusing(StubHixlModule):
            class Hixl(StubHixlModule.Hixl):
                def register_mem(self, desc, mem_type):
                    return (2, 0)

        api = real_hixl_api_on(Refusing)
        agent = api.create_agent("reader", {"local_engine": "reader@node-a"})
        with self.assertRaises(RuntimeError):
            api.register_memory(agent, {"window-0": bytearray(32)})

    def test_connect_checks_status_and_returns_the_engine_identity(self):
        api = self.api()
        agent = api.create_agent("reader", {"local_engine": "reader@node-a"})
        connection = api.connect(agent, {"endpoint": "hixl://source:9700"})
        self.assertEqual(connection, "hixl://source:9700")

        class Refusing(StubHixlModule):
            class Hixl(StubHixlModule.Hixl):
                def connect(self, remote_engine, timeout_in_millis=1000):
                    return 4

        refusing = real_hixl_api_on(Refusing)
        refusing_agent = refusing.create_agent(
            "reader", {"local_engine": "reader@node-a"}
        )
        with self.assertRaises(RuntimeError):
            refusing.connect(refusing_agent, {"endpoint": "hixl://source:9700"})

    def test_read_submits_the_pinned_pull_shape(self):
        api = self.api()
        agent = api.create_agent("reader", {"local_engine": "reader@node-a"})
        registration = api.register_memory(agent, {"window-0": bytearray(32)})
        connection = api.connect(agent, {"endpoint": "hixl://source:9700"})
        handle = api.submit_read(
            agent,
            registration,
            connection,
            "window-0",
            {"addr": 0x500000000000, "length": 8},
            8,
        )
        kind, remote_engine, op, descs = agent.client.calls[-1]
        self.assertEqual(kind, "transfer_async")
        self.assertEqual(remote_engine, "hixl://source:9700")
        self.assertEqual(op, StubHixlModule.TransferOp.READ)
        self.assertEqual(len(descs), 1)
        self.assertEqual(descs[0].local_addr, registration.windows["window-0"]["addr"])
        self.assertEqual(descs[0].remote_addr, 0x500000000000)
        self.assertEqual(descs[0].len, 8)
        self.assertIsInstance(handle, str)

    def test_write_is_refused_on_the_pinned_binding(self):
        from gpustack_model_transfer.backends.hixl.errors import TransferRefusedError

        api = self.api()
        agent = api.create_agent("reader", {"local_engine": "reader@node-a"})
        registration = api.register_memory(agent, {"window-0": bytearray(32)})
        connection = api.connect(agent, {"endpoint": "hixl://source:9700"})
        with self.assertRaises(TransferRefusedError):
            api.submit_write(
                agent,
                registration,
                connection,
                "window-0",
                {"addr": 0x500000000000, "length": 8},
                8,
            )
        self.assertFalse(
            [call for call in agent.client.calls if call[0] == "transfer_async"]
        )

    def test_a_source_without_an_address_is_refused(self):
        api = self.api()
        agent = api.create_agent("reader", {"local_engine": "reader@node-a"})
        registration = api.register_memory(agent, {"window-0": bytearray(32)})
        connection = api.connect(agent, {"endpoint": "hixl://source:9700"})
        with self.assertRaises(ValueError):
            api.submit_read(
                agent,
                registration,
                connection,
                "window-0",
                {"file": "checkpoint.safetensors", "offset": 0},
                8,
            )

    def test_a_transfer_over_the_window_is_refused(self):
        api = self.api()
        agent = api.create_agent("reader", {"local_engine": "reader@node-a"})
        registration = api.register_memory(agent, {"window-0": bytearray(32)})
        connection = api.connect(agent, {"endpoint": "hixl://source:9700"})
        with self.assertRaises(ValueError):
            api.submit_read(
                agent,
                registration,
                connection,
                "window-0",
                {"addr": 0x500000000000, "length": 8},
                64,
            )

    def test_a_backend_transfer_refusal_is_a_typed_refusal(self):
        from gpustack_model_transfer.backends.hixl.errors import TransferRefusedError

        class Refusing(StubHixlModule):
            class Hixl(StubHixlModule.Hixl):
                def transfer_async(self, remote_engine, op, op_descs):
                    return (5, 0)

        agent = real_hixl_api_on(Refusing).create_agent(
            "reader", {"local_engine": "reader@node-a"}
        )
        registration = real_hixl_api_on(Refusing).register_memory(
            agent, {"window-0": bytearray(32)}
        )
        with self.assertRaises(TransferRefusedError):
            real_hixl_api_on(Refusing).submit_read(
                agent,
                registration,
                "hixl://source:9700",
                "window-0",
                {"addr": 0x500000000000, "length": 8},
                8,
            )

    def test_poll_maps_the_completion_answer(self):
        from gpustack_model_transfer.backends.hixl.runtime import TransferOutcome

        api = real_hixl_api_on(StubHixlModule)
        agent = api.create_agent("reader", {"local_engine": "reader@node-a"})
        outcome = api.poll(agent, "7")
        self.assertIsInstance(outcome, TransferOutcome)
        self.assertEqual(outcome.state, "succeeded")

    def test_poll_keeps_a_timeout_unresolved_and_retained(self):
        # The pinned interface releases a request only on COMPLETED or
        # FAILED; a TIMEOUT stays non-terminal so the caller keeps the
        # operation and its buffers retained until a qualified fence.
        api = self.api()

        class Timing(StubHixlModule):
            class Hixl(StubHixlModule.Hixl):
                def get_transfer_status(self, request):
                    return (
                        StubHixlModule.SUCCESS,
                        StubHixlModule.TransferStatus.TIMEOUT,
                    )

        api = real_hixl_api_on(Timing)
        agent = api.create_agent("reader", {"local_engine": "reader@node-a"})
        outcome = api.poll(agent, "7")
        self.assertEqual(outcome.state, "pending")
        self.assertIn("not released", outcome.detail)

    def test_poll_maps_an_unresolved_enum_to_pending(self):
        api = self.api()

        class Odd(StubHixlModule):
            class Hixl(StubHixlModule.Hixl):
                def get_transfer_status(self, request):
                    return (StubHixlModule.SUCCESS, "SOMETHING_NEW")

        api = real_hixl_api_on(Odd)
        agent = api.create_agent("reader", {"local_engine": "reader@node-a"})
        outcome = api.poll(agent, "7")
        self.assertEqual(outcome.state, "pending")

    def test_poll_maps_waiting_to_pending(self):
        class Waiting(StubHixlModule):
            class Hixl(StubHixlModule.Hixl):
                def get_transfer_status(self, request):
                    return (
                        StubHixlModule.SUCCESS,
                        StubHixlModule.TransferStatus.WAITING,
                    )

        waiting_api = real_hixl_api_on(Waiting)
        waiting_agent = waiting_api.create_agent(
            "reader", {"local_engine": "reader@node-a"}
        )
        self.assertEqual(waiting_api.poll(waiting_agent, "7").state, "pending")

    def test_poll_refuses_a_failed_observation_instead_of_inventing_state(self):
        api = self.api()

        class Blind(StubHixlModule):
            class Hixl(StubHixlModule.Hixl):
                def get_transfer_status(self, request):
                    return (6, StubHixlModule.TransferStatus.WAITING)

        api = real_hixl_api_on(Blind)
        agent = api.create_agent("reader", {"local_engine": "reader@node-a"})
        with self.assertRaises(RuntimeError):
            api.poll(agent, "7")

    def test_a_non_numeric_operation_id_is_refused(self):
        api = self.api()
        with self.assertRaises(ValueError):
            api.poll(None, "op-1")

    def test_teardown_uses_the_pinned_disconnect_and_deregister_mem(self):
        api = self.api()
        agent = api.create_agent("reader", {"local_engine": "reader@node-a"})
        registration = api.register_memory(agent, {"window-0": bytearray(32)})
        connection = api.connect(agent, {"endpoint": "hixl://source:9700"})
        api.disconnect(agent, connection)
        window_handle = registration.handles["window-0"]
        api.deregister(agent, registration)
        # A successful deregistration releases its handle exactly once.
        self.assertEqual(registration.handles, {})
        disconnects = [call for call in agent.client.calls if call[0] == "disconnect"]
        deregisters = [
            call for call in agent.client.calls if call[0] == "deregister_mem"
        ]
        self.assertEqual(disconnects, [("disconnect", "hixl://source:9700")])
        self.assertEqual(deregisters, [("deregister_mem", window_handle)])


if __name__ == "__main__":
    unittest.main()


class TestPartialRollbackOwnership(unittest.TestCase):
    def test_only_outstanding_handles_are_retained(self):
        from gpustack_model_transfer.backends.hixl.runtime import (
            RegistrationRetainedError,
            release_retained,
        )

        for raises in (False, True):
            with self.subTest(raises=raises):

                class Partial(StubHixlModule):
                    class Hixl(StubHixlModule.Hixl):
                        def register_mem(self, desc, mem_type):
                            self.next_handle += 1
                            if self.next_handle == 1004:
                                return (2, 0)
                            return (StubHixlModule.SUCCESS, self.next_handle)

                        def deregister_mem(self, handle, raises=raises):
                            if handle == 1002:
                                if raises:
                                    raise RuntimeError("native failure")
                                return 9
                            return StubHixlModule.SUCCESS

                api = real_hixl_api_on(Partial)
                agent = api.create_agent("reader", {"local_engine": "reader@node"})
                with self.assertRaises(RegistrationRetainedError) as caught:
                    api.register_memory(
                        agent, {f"w{i}": bytearray(16) for i in range(4)}
                    )
                retained = caught.exception.retainment
                try:
                    self.assertEqual(retained.handles, {"w0": 1001, "w1": 1002})
                finally:
                    release_retained(retained)
