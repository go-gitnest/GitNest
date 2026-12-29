# Deprecation

An endpoint remains available for at least two minor releases after deprecation is announced. During the overlap it sends `Deprecation: true`, a `Sunset` date, and a `Link` header with the migration page. Deprecated use increments the instance counter exposed by the metrics endpoint. A version is not removed before its documented sunset.

