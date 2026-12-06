# smn-imp

Implementacion example y frontend para la API del smn que uso a diario

## Arranque

```sh
cp smn-imp.example.toml smn-imp.toml
chmod 600 smn-imp.toml
# edita smn-imp.toml
go build -o smn-imp ./src
./smn-imp
```

Para compilar:

```sh
go build -o smn-imp ./src
```

El binario escucha en `:9072` por defecto:

```sh
curl 'http://localhost:9072/?w=Bariloche'
curl 'http://localhost:9072/basic/?w=Cordoba'
curl 'http://localhost:9072/dot/?lat=-34.6&lon=-58.4'
curl 'http://localhost:9072/?raw=1'
```

## Interfaces (`[ui]`)

- `auto`: curl/wget/httpie reciben texto; el resto recibe `auto_browser`.
- `basic`: la página HTML con el pronóstico coloreado.
- `dotted`: la interfaz de canvas animado; consume `/api/v1/forecast`.
- `text`: texto plano siempre.

Cada ruta de `[ui.routes]` puede fijar una interfaz distinta, por ejemplo `/`,
`/basic/`, `/text/` y `/dot/`.

## Subdominios

Cada hostname de `[ui.hosts]` puede servir un frontend distinto. Tiene prioridad
sobre `[ui.routes]`; el proxy debe conservar el `Host` original.

```toml
[ui.hosts]
"clima.example.com"  = "auto"
"texto.example.com"  = "text"
"basico.example.com" = "basic"
"puntos.example.com" = "dotted"
```

## Caché

Cada ubicación se guarda en memoria. Mientras está fresca se sirve al instante;
al cumplirse `cache.revalidate` se sirve la copia vieja y se refresca en
segundo plano. Si el reporte del SMN cambió, la siguiente respuesta ya trae los
datos nuevos. Pasado `cache.stale_ttl` sin poder refrescar, la entrada caduca.

## Licencia

GPL-2.0-only. Ver `LICENSE`.
