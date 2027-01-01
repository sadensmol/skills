from collections import Counter

import pytest


def pytest_collection_finish(session):
    requested = Counter(node.removeprefix("./") for node in session.config.args)
    collected = Counter(item.nodeid for item in session.items)
    if not requested or requested != collected or any(count != 1 for count in requested.values()):
        pytest.exit(
            f"Cannot scope pytest assertions exactly: requested {sorted(requested)}; "
            f"collected {sorted(collected)}",
            returncode=pytest.ExitCode.USAGE_ERROR,
        )
