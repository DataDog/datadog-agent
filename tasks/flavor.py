import enum


# TODO: use StrEnum when we move to Python 3.11
class AgentFlavor(enum.Enum):
    base = 1
    iot = 2
    heroku = 3
    dogstatsd = 4
    fips = 5
    recorder = 6

    def is_iot(self):
        return self == type(self).iot

    def is_fips(self):
        return self == type(self).fips

    def fips_backend(self):
        return FipsBackend.fips140 if self.is_fips() else FipsBackend.none


class FipsBackend(enum.StrEnum):
    none = enum.auto()
    msgo = enum.auto()  # Microsoft Go's systemcrypto: OpenSSL on Linux, CNG on Windows (legacy)
    boringcrypto = enum.auto()  # upstream Go's BoringSSL backend (legacy)
    fips140 = enum.auto()  # upstream Go's FIPS 140-3 module, linked via GOFIPS140 (go.dev/doc/security/fips140)

    def agent_flavor(self):
        return AgentFlavor.fips if self in (FipsBackend.msgo, FipsBackend.fips140) else AgentFlavor.base
