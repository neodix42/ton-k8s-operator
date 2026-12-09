"""Configure a StatefulSet replica's UDP endpoints before starting MyTonCtrl."""

import fcntl
import ipaddress
import json
import os
import resource
import stat
import sys
import tempfile
from pathlib import Path


def read_state(path):
    try:
        metadata = path.lstat()
    except FileNotFoundError:
        return None, None
    if not stat.S_ISREG(metadata.st_mode):
        raise ValueError(f"{path.name} must be a regular file")
    text = path.read_text()
    if not text.strip() and path.name == ".initializing":
        return None, None
    value = json.loads(text)
    if not isinstance(value, dict):
        raise ValueError(f"{path.name} must be a JSON object")
    return value, metadata


def replace_state(path, value, metadata):
    fd, temporary = tempfile.mkstemp(prefix=".dmz-", dir=path.parent)
    try:
        with os.fdopen(fd, "w") as stream:
            os.fchown(stream.fileno(), metadata.st_uid, metadata.st_gid)
            os.fchmod(stream.fileno(), stat.S_IMODE(metadata.st_mode))
            json.dump(value, stream, indent=2)
            stream.write("\n")
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temporary, path)
        directory = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(directory)
        finally:
            os.close(directory)
    finally:
        Path(temporary).unlink(missing_ok=True)


def configure_addresses(config, ip, adnl_port, quic_port, initialized):
    addrs = config.get("addrs")
    if not isinstance(addrs, list) or not all(isinstance(addr, dict) for addr in addrs):
        raise ValueError("validator config.json has no valid address list")
    adnl = [addr for addr in addrs if addr.get("@type") == "engine.addr"]
    quic = [addr for addr in addrs if addr.get("@type") == "engine.quicAddr"]
    if len(adnl) != 1 or len(quic) > 1 or len(addrs) != len(adnl) + len(quic):
        raise ValueError("DMZ routing requires one IPv4 ADNL address and at most one QUIC address")

    adnl[0].update(ip=ip, port=adnl_port)
    if quic:
        quic[0].update(ip=ip, port=quic_port)
    elif initialized:
        # Match MyTonCtrl's default QUIC category when enabling its console.
        if 2 not in adnl[0].get("categories", []):
            raise ValueError("configure a QUIC address for this validator's ADNL categories before enabling DMZ routing")
        addrs.append({
            "@type": "engine.quicAddr", "ip": ip, "port": quic_port,
            "categories": [2], "priority_categories": [],
        })


def configure_persisted_endpoints(work, public_ip, adnl_port, quic_port):
    state = work / "controller"
    state.mkdir(exist_ok=True)
    config_path = work / "db/config.json"
    pending_path = state / ".initializing"
    settings = {
        "PUBLIC_IP": str(public_ip),
        "VALIDATOR_PORT": str(adnl_port),
        "QUIC_PORT": str(quic_port),
    }
    ip = int(public_ip)
    if ip >= 2 ** 31:
        ip -= 2 ** 32  # TON serializes IPv4 addresses as signed TL integers.

    with (state / ".container.lock").open("a") as lock:
        fcntl.flock(lock.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        initialized = (state / "initialized.json").is_file()
        config, config_metadata = read_state(config_path)
        pending, pending_metadata = read_state(pending_path)
        if initialized and config is None:
            raise ValueError("initialized validator is missing config.json")
        if config is not None:
            before = json.dumps(config)
            configure_addresses(config, ip, adnl_port, quic_port, initialized)
        if pending is not None:
            saved = pending.get("installer_environment")
            if not isinstance(saved, dict):
                raise ValueError("interrupted initialization state has no installer environment")
        if config is not None and json.dumps(config) != before:
            replace_state(config_path, config, config_metadata)
        if pending is not None and any(saved.get(key) != value for key, value in settings.items()):
            saved.update(settings)
            replace_state(pending_path, pending, pending_metadata)
    return settings


def main():
    resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
    fleet_name, adnl_base, quic_base, *command = sys.argv[1:]
    pod_name = os.environ["KUBETON_DMZ_POD_NAME"]
    name, _, ordinal = pod_name.rpartition("-")
    if name != fleet_name or not ordinal.isdecimal():
        raise ValueError("could not determine the TON StatefulSet pod ordinal")
    adnl_port = int(adnl_base) + int(ordinal)
    quic_port = int(quic_base) + int(ordinal)
    if not (1 <= adnl_port <= 65535 and 1 <= quic_port <= 65535 and adnl_port != quic_port):
        raise ValueError("invalid UDP port for this TON pod ordinal")
    public_ip = ipaddress.IPv4Address(os.environ["PUBLIC_IP"])
    settings = configure_persisted_endpoints(Path("/var/ton-work"), public_ip, adnl_port, quic_port)
    print(f"DMZ endpoints for {pod_name}: {public_ip}:{adnl_port} ADNL, {public_ip}:{quic_port} QUIC", flush=True)
    os.execvpe(command[0], command, {**os.environ, **settings})


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError) as error:
        sys.exit(f"Cannot configure TON DMZ endpoints: {error}")
